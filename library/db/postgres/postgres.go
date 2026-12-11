package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"math/rand/v2"
	"net"
	"strings"
	"time"

	errors "github.com/Laisky/errors/v2"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// DB postgres db
type DB struct {
	DB *sql.DB
}

// DialInfo postgres dial info
type DialInfo struct {
	Addr,
	DBName,
	User,
	Pwd string
}

// BuildDSN builds a PostgreSQL keyword/value DSN for shared database clients.
// Simple values are written unchanged; empty values and values with spaces,
// quotes or backslashes are quoted as libpq requires, so a passwordless login
// or a password with a space no longer swallows the following keyword.
func BuildDSN(dialInfo DialInfo) string {
	return "host=" + dsnValue(dialInfo.Addr) +
		" user=" + dsnValue(dialInfo.User) +
		" password=" + dsnValue(dialInfo.Pwd) +
		" dbname=" + dsnValue(dialInfo.DBName) +
		" port=5432 sslmode=prefer TimeZone=UTC"
}

// dsnValue quotes one keyword/value DSN value when libpq parsing would otherwise change it.
func dsnValue(value string) string {
	if value != "" && !strings.ContainsAny(value, " \t\n\r\v\f'\\") {
		return value
	}
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(value) + "'"
}

const (
	startupTimeout    = 25 * time.Second
	pingTimeout       = 3 * time.Second
	startupAttempts   = 7
	startupBackoff    = 500 * time.Millisecond
	maxStartupBackoff = 4 * time.Second
)

// NewDB opens one PostgreSQL pool and verifies it at startup. Only the ping is retried.
func NewDB(ctx context.Context, dialInfo DialInfo) (*DB, error) {
	db, err := sql.Open("pgx", BuildDSN(dialInfo))
	if err != nil {
		return nil, errors.Wrap(err, "open postgres pool")
	}
	return prepareDB(ctx, db)
}

// prepareDB takes ownership of db. A failed startup must not leave behind the pool or its worker.
func prepareDB(ctx context.Context, db *sql.DB) (*DB, error) {
	db.SetMaxIdleConns(6)
	db.SetMaxOpenConns(50)
	db.SetConnMaxLifetime(time.Hour)
	if err := waitForStartup(ctx, db.PingContext); err != nil {
		err = errors.Wrap(err, "ping postgres at startup")
		if closeErr := db.Close(); closeErr != nil {
			err = errors.Join(err, errors.Wrap(closeErr, "close failed postgres pool"))
		}
		return nil, err
	}
	return &DB{DB: db}, nil
}

// waitForStartup pings serially on the same pool and respects both caller and startup deadlines.
func waitForStartup(ctx context.Context, ping func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()

	backoff := startupBackoff
	var lastErr error
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return errors.Wrap(errors.Join(err, lastErr), "postgres startup retry canceled")
		}

		attemptCtx, stop := context.WithTimeout(ctx, pingTimeout)
		lastErr = ping(attemptCtx)
		stop()
		if err := ctx.Err(); err != nil {
			return errors.Wrap(errors.Join(err, lastErr), "postgres startup retry canceled")
		}
		if lastErr == nil {
			return nil
		}
		if attempt == startupAttempts || !retryableStartupError(lastErr) {
			return errors.Wrapf(lastErr, "postgres not ready after %d attempt(s)", attempt)
		}

		// Equal jitter spreads restarts without letting every replica try again immediately.
		delay := backoff/2 + rand.N(backoff/2) //nolint:gosec // scheduling jitter, not a secret
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Wrap(errors.Join(ctx.Err(), lastErr), "waiting to retry postgres startup")
		case <-timer.C:
		}
		backoff = min(backoff*2, maxStartupBackoff)
	}
}

// retryableStartupError keeps authentication and invalid configuration failures immediate.
// Every resolver failure is retried within the same budget: Docker's embedded DNS
// answers NXDOMAIN for a service alias until its container joins the network.
func retryableStartupError(err error) bool {
	var serverErr *pgconn.PgError
	if errors.As(err, &serverErr) {
		switch serverErr.Code {
		case "57P01", "57P02", "57P03", "53300": // Shutdown, startup, or connection limit.
			return true
		default:
			return false
		}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var networkErr *net.OpError
	return errors.As(err, &networkErr) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF)
}
