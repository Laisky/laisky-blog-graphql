package files

import (
	"context"
	"database/sql"
	"hash/fnv"
	"math/rand/v2"
	"time"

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
	contended := false
	admitted := false
	interval := 20 * time.Millisecond
	mutate := func(tx *sql.Tx) error {
		if err := admission.Err(); err != nil {
			return err
		}
		admitted = true
		return fn(tx)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if contended && admission.Err() != nil {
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
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.Is(err, errTenantLockContended) {
			if contended && admission.Err() != nil && errors.Is(err, context.DeadlineExceeded) {
				return NewError(ErrCodeResourceBusy, "resource busy", true)
			}
			return err
		}
		contended = true
		// Each try has already returned its connection before we sleep.
		delay := interval + rand.N(interval) //nolint:gosec // scheduling jitter
		interval = min(interval*2, 100*time.Millisecond)
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-admission.Done():
		}
		timer.Stop()
	}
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

// finishMutation runs the callback and commits; no post-admission failure is
// converted into retryable contention. The caller always defers rollback.
func finishMutation(tx *sql.Tx, fn func(tx *sql.Tx) error) error {
	if err := fn(tx); err != nil {
		return errors.WithStack(normalizeRevisionError(err))
	}
	return errors.Wrap(tx.Commit(), "commit mutation transaction")
}

// withTenantLock routes all namespace writers through the same transaction.
func (s *Service) withTenantLock(ctx context.Context, apiKeyHash string, fn func(tx *sql.Tx) error) error {
	return s.lockProvider.WithTenantLock(ctx, s.db, s.isPostgres, apiKeyHash, fn)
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
