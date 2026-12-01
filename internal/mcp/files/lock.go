package files

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"hash/fnv"
	"math/rand/v2"
	"time"

	"github.com/Laisky/zap"

	errors "github.com/Laisky/errors/v2"
)

// LockProvider serializes file mutations for one authenticated tenant.
type LockProvider interface {
	WithTenantLock(ctx context.Context, db *sql.DB, isPostgres bool, apiKeyHash string, fn func(tx *sql.Tx) error) error
}

// DefaultLockProvider implements the database-backed mutation transaction.
type DefaultLockProvider struct{}

const tenantLockWait = 5 * time.Second

// errTenantLockContended is private and returned only before invoking mutation code.
var errTenantLockContended = errors.New("tenant lock contended")

// WithTenantLock waits for write admission and executes fn at most once.
func (DefaultLockProvider) WithTenantLock(ctx context.Context, db *sql.DB, isPostgres bool, apiKeyHash string, fn func(tx *sql.Tx) error) error {
	return withTenantLockWait(ctx, db, isPostgres, apiKeyHash, tenantLockWait, fn)
}

func withTenantLockWait(ctx context.Context, db *sql.DB, isPostgres bool, apiKeyHash string, wait time.Duration, fn func(*sql.Tx) error) error {
	if db == nil {
		return errors.New("db is required")
	}
	admission, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	deadline, _ := admission.Deadline()
	contended := false
	admitted := false
	interval := 20 * time.Millisecond
	mutate := func(tx *sql.Tx) error {
		if err := admission.Err(); err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
		admitted = true
		return fn(tx)
	}
	for {
		if err := callerAdmissionCause(ctx); err != nil {
			return callerAdmissionError(err)
		}
		// The poll timer can wake before the context timer delivers its signal.
		if contended && !time.Now().Before(deadline) {
			return NewError(ErrCodeResourceBusy, "resource busy", true)
		}

		var err error
		if isPostgres {
			err = tryPostgresTenantLock(ctx, admission, db, apiKeyHash, mutate)
		} else {
			err = withSQLiteWriteIntent(ctx, admission, db, mutate)
		}
		if admitted {
			// Mutation and commit outcomes are never retried or reclassified.
			return err
		}
		// database/sql can already have rolled back this private transaction
		// when a caller context ends during its probe.
		if cause := callerAdmissionCause(ctx); cause != nil && (errors.Is(err, cause) || errors.Is(err, errTenantLockContended) || errors.Is(err, sql.ErrTxDone)) {
			return callerAdmissionError(cause)
		}
		if !errors.Is(err, errTenantLockContended) {
			if contended && !time.Now().Before(deadline) && errors.Is(err, context.DeadlineExceeded) {
				return NewError(ErrCodeResourceBusy, "resource busy", true)
			}
			return &mutationFailureError{phase: "admit mutation", cause: err}
		}
		contended = true
		// Each try has already returned its connection before we sleep.
		delay := interval + rand.N(interval) //nolint:gosec // scheduling jitter
		interval = min(interval*2, 100*time.Millisecond)
		timer := time.NewTimer(min(delay, time.Until(deadline)))
		select {
		case <-timer.C:
		case <-admission.Done():
		}
		timer.Stop()
	}
}

// callerAdmissionCause distinguishes the caller's own deadline from the
// service's wait budget even if the caller timer has not signaled yet.
func callerAdmissionCause(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func tryPostgresTenantLock(ctx, admission context.Context, db *sql.DB, apiKeyHash string, fn func(*sql.Tx) error) error {
	conn, err := db.Conn(admission)
	if err != nil {
		return errors.Wrap(err, "reserve mutation connection")
	}
	defer func() { _ = conn.Close() }()
	// Advisory admission itself is a SELECT. READ COMMITTED prevents that
	// statement from pinning a stale snapshot before the preceding commit.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return errors.Wrap(err, "begin mutation transaction")
	}
	defer func() { _ = tx.Rollback() }()
	var locked bool
	if err := tx.QueryRowContext(admission, "SELECT pg_try_advisory_xact_lock($1)", tenantLockKey(apiKeyHash)).Scan(&locked); err != nil {
		return errors.Wrap(err, "acquire tenant advisory lock")
	}
	if !locked {
		return errTenantLockContended
	}
	return finishMutation(tx, fn)
}

// mutationFailureError is an unexpected transaction failure, not a safe replay.
type mutationFailureError struct {
	phase string
	cause error
}

func (e *mutationFailureError) Error() string { return e.phase }
func (e *mutationFailureError) Unwrap() error { return e.cause }

// finishMutation runs the callback and commits; no post-admission failure is
// converted into retryable contention. The caller always defers rollback.
func finishMutation(tx *sql.Tx, fn func(tx *sql.Tx) error) error {
	if err := fn(tx); err != nil {
		err = normalizeRevisionError(err)
		if IsExpectedError(err) {
			return errors.WithStack(err)
		}
		return &mutationFailureError{phase: "execute mutation transaction", cause: err}
	}
	if err := tx.Commit(); err != nil {
		return &mutationFailureError{phase: "commit mutation transaction", cause: err}
	}
	return nil
}

// withTenantLock routes all namespace writers through the same transaction.
func (s *Service) withTenantLock(ctx context.Context, apiKeyHash string, fn func(tx *sql.Tx) error) error {
	err := s.lockProvider.WithTenantLock(ctx, s.db, s.isPostgres, apiKeyHash, fn)
	var failure *mutationFailureError
	if errors.As(err, &failure) {
		fields := []zap.Field{zap.String("phase", failure.phase), zap.String("cause_kind", mutationFailureKind(failure.cause))}
		var sqlError interface{ SQLState() string }
		if errors.As(failure, &sqlError) {
			fields = append(fields, zap.String("sqlstate", sqlError.SQLState()))
		}
		s.LoggerFromContext(ctx).Error("file mutation transaction failed", fields...)
	}
	return err
}

// mutationFailureKind provides a safe diagnostic without logging driver details,
// SQL text, or values from a rejected row.
func mutationFailureKind(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, driver.ErrBadConn), errors.Is(err, sql.ErrConnDone):
		return "connection_unavailable"
	case errors.Is(err, sql.ErrTxDone):
		return "transaction_closed"
	default:
		return "database_failure"
	}
}

// tenantLockKey maps an opaque tenant ID to a PostgreSQL scheduling key, not
// to a credential verifier. The negative range is disjoint from the previous
// nonnegative project keys; all replicas derive the same value.
func tenantLockKey(tenantID string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("mcp-fileio-tenant-mutation:v1\x00"))
	_, _ = h.Write([]byte(tenantID))
	return int64(h.Sum64()>>1) | (-1 << 63)
}
