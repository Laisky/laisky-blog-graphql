package postgres

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

func TestStartupRetriesTransientConnectionAndDatabaseFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		const steps = 4
		failures := []error{
			fmt.Errorf("connect: %w", &net.OpError{Op: "dial", Net: "tcp", Err: io.ErrUnexpectedEOF}),
			&pgconn.PgError{Code: "57P03", Message: "database system is starting up"},
			&pgconn.PgError{Code: "53300", Message: "too many connections"},
			nil,
		}
		attempt := 0
		err := waitForStartup(t.Context(), func(ctx context.Context) error {
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.LessOrEqual(t, deadline.Sub(time.Now()), pingTimeout)
			require.Less(t, attempt, steps)
			attempt++
			return failures[attempt-1]
		})
		require.NoError(t, err)
		require.Equal(t, steps, attempt)
		require.GreaterOrEqual(t, time.Since(start), 1750*time.Millisecond)
		require.Less(t, time.Since(start), 3500*time.Millisecond)
	})
}

func TestStartupUsesTheSamePoolAfterDatabaseBecomesReady(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectPing().WillReturnError(&pgconn.PgError{Code: "57P03"})
	mock.ExpectPing()
	mock.ExpectClose()

	handle, err := prepareDB(t.Context(), db)
	require.NoError(t, err)
	require.Same(t, db, handle.DB)
	require.NoError(t, handle.DB.Close())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestStartupDoesNotRetryPermanentErrorsAndClosesPool(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"invalid credentials", &pgconn.PgError{Code: "28P01"}},
		{"database does not exist", &pgconn.PgError{Code: "3D000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			mock.ExpectPing().WillReturnError(tc.err)
			mock.ExpectClose()

			handle, err := prepareDB(t.Context(), db)
			require.Nil(t, handle)
			require.ErrorIs(t, err, tc.err)
			require.ErrorContains(t, err, "after 1 attempt")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestStartupStopsAtAttemptLimitOnFastFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		attempts := 0
		err := waitForStartup(t.Context(), func(context.Context) error {
			attempts++
			return io.EOF
		})
		require.Equal(t, startupAttempts, attempts)
		require.ErrorIs(t, err, io.EOF)
		require.Positive(t, time.Since(start))
		require.LessOrEqual(t, time.Since(start), startupTimeout)
	})
}

func TestStartupCallerCancellationInterruptsBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		calls := 0
		err := waitForStartup(ctx, func(context.Context) error {
			calls++
			return io.EOF
		})
		require.Equal(t, 1, calls)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, io.EOF)
	})
}

func TestStalledPingsRespectStartupDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		attempts := 0
		err := waitForStartup(t.Context(), func(ctx context.Context) error {
			attempts++
			<-ctx.Done()
			return fmt.Errorf("fixture stalled: %w", ctx.Err())
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Greater(t, attempts, 1)
		require.LessOrEqual(t, attempts, startupAttempts)
		require.LessOrEqual(t, time.Since(start), startupTimeout)
	})
}

// notFound is the resolver answer Docker's embedded DNS gives while a service alias is not registered yet.
func notFound(host string) *net.DNSError {
	return &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// pgxConnectError returns the error a real pgx ping reports when host resolution fails.
func pgxConnectError(t *testing.T, lookupErr error) error {
	t.Helper()
	cfg, err := pgx.ParseConfig(BuildDSN(DialInfo{Addr: "postgres.internal", DBName: "mcp", User: "mcp", Pwd: "secret"}))
	require.NoError(t, err)
	cfg.LookupFunc = func(context.Context, string) ([]string, error) { return nil, lookupErr }
	db := stdlib.OpenDB(*cfg)
	defer func() { require.NoError(t, db.Close()) }()
	pingErr := db.PingContext(t.Context())
	require.Error(t, pingErr)
	return pingErr
}

func TestStartupRetriesDNSFailuresWithinTheSameBudget(t *testing.T) {
	realNotFound := pgxConnectError(t, notFound("postgres.internal"))
	var dnsErr *net.DNSError
	require.ErrorAs(t, realNotFound, &dnsErr, "pgx must keep the resolver error in its chain")
	require.NotContains(t, realNotFound.Error(), "secret", "connection errors must not reveal the password")

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"name not found", notFound("postgres")},
		{"name not found inside a dial error", &net.OpError{Op: "dial", Net: "tcp", Err: notFound("postgres")}},
		{"temporary resolver failure", &net.DNSError{Err: "server misbehaving", Name: "postgres", IsTemporary: true}},
		{"real pgx connect error", realNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.True(t, retryableStartupError(tc.err))
			synctest.Test(t, func(t *testing.T) {
				attempts := 0
				err := waitForStartup(t.Context(), func(context.Context) error {
					attempts++
					if attempts < 3 {
						return tc.err
					}
					return nil
				})
				require.NoError(t, err)
				require.Equal(t, 3, attempts)
			})
		})
	}
}

func TestStartupGivesUpOnAPermanentlyUnknownHostAndClosesPool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, err := pgx.ParseConfig(BuildDSN(DialInfo{Addr: "missing.invalid", DBName: "mcp", User: "mcp"}))
		require.NoError(t, err)
		lookups := 0
		cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) {
			lookups++
			return nil, notFound(host)
		}
		db := stdlib.OpenDB(*cfg)

		start := time.Now()
		handle, err := prepareDB(t.Context(), db)
		require.Nil(t, handle)
		var dnsErr *net.DNSError
		require.ErrorAs(t, err, &dnsErr)
		require.ErrorContains(t, err, fmt.Sprintf("after %d attempt", startupAttempts))
		// sslmode=prefer resolves once for each TLS and plaintext fallback of a ping.
		require.Equal(t, 2*startupAttempts, lookups)
		require.LessOrEqual(t, time.Since(start), startupTimeout)
		require.ErrorContains(t, db.PingContext(t.Context()), "sql: database is closed")
	})
}

func TestStartupCancellationInterruptsDNSBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		err := waitForStartup(ctx, func(context.Context) error {
			calls++
			cancel()
			return notFound("postgres")
		})
		require.Equal(t, 1, calls)
		require.ErrorIs(t, err, context.Canceled)
	})
}
