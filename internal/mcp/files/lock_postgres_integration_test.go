package files

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

// openPostgresTestDB opens a PostgreSQL database for advisory-lock integration tests.
func openPostgresTestDB(t *testing.T) *sql.DB {
	t.Helper()

	dsn := os.Getenv("MCP_FILES_TEST_POSTGRES_DSN")
	if dsn == "" {
		dsn = os.Getenv("FILEIO_TEST_POSTGRES_DSN")
	}
	if dsn == "" {
		t.Skip("MCP_FILES_TEST_POSTGRES_DSN and FILEIO_TEST_POSTGRES_DSN are not set")
	}

	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.PingContext(context.Background()))
	return db
}

// TestDefaultLockProviderPostgresAdmission verifies actual database-scoped
// contention, independence across tenant keys and release on rollback.
func TestDefaultLockProviderPostgresAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dbA, dbB := openPostgresTestDB(t), openPostgresTestDB(t)
	tx, err := dbA.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	// Hold the same key on an independent connection, as another replica can.
	_, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", tenantLockKey(t.Name()))
	require.NoError(t, err)
	lock := DefaultLockProvider{}
	calls := 0
	fn := func(*sql.Tx) error { calls++; return nil }
	started := time.Now()
	err = lock.WithTenantLock(ctx, dbB, true, t.Name(), fn)
	require.GreaterOrEqual(t, time.Since(started), 5*time.Second)
	require.Less(t, time.Since(started), 6*time.Second)
	require.True(t, IsCode(err, ErrCodeResourceBusy), "%v", err)
	require.Zero(t, calls)
	require.NoError(t, lock.WithTenantLock(ctx, dbB, true, t.Name()+"-other", fn))
	require.NoError(t, tx.Rollback())
	require.NoError(t, lock.WithTenantLock(ctx, dbB, true, t.Name(), fn))
	require.Equal(t, 2, calls)
}

// TestPostgresTenantWaitReleasesPoolAndHonorsCancellation keeps one tenant
// locked on another replica while an unrelated tenant uses the sole pool slot.
func TestPostgresTenantWaitReleasesPoolAndHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	holder, waiter := openPostgresTestDB(t), openPostgresTestDB(t)
	waiter.SetMaxOpenConns(1)
	tx, err := holder.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", tenantLockKey(t.Name()))
	require.NoError(t, err)

	blocked, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	lock := DefaultLockProvider{}
	go func() {
		done <- lock.WithTenantLock(blocked, waiter, true, t.Name(), func(*sql.Tx) error {
			return errors.New("mutation unexpectedly ran under the held lock")
		})
	}()
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("tenant wait returned before cancellation: %v", err)
	default:
	}
	unrelated, stopUnrelated := context.WithTimeout(ctx, time.Second)
	defer stopUnrelated()
	require.NoError(t, lock.WithTenantLock(unrelated, waiter, true, t.Name()+"/unrelated", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(unrelated, "SELECT 1")
		return err
	}))
	stop()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, IsCode(err, ErrCodeResourceBusy))
	case <-time.After(time.Second):
		t.Fatal("admission did not stop when the caller canceled")
	}
}

// TestPostgresTenantWaitDoesNotLimitAdmittedMutation verifies that the
// lock wait deadline is not the lifetime of an admitted SQL transaction.
func TestPostgresTenantWaitDoesNotLimitAdmittedMutation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	db := openPostgresTestDB(t)
	n := 0
	require.NoError(t, withTenantLockWait(ctx, db, true, t.Name(), time.Second, func(tx *sql.Tx) error {
		n++
		// Let the admission deadline elapse before doing the actual SQL work.
		time.Sleep(1100 * time.Millisecond)
		_, err := tx.ExecContext(ctx, "SELECT 1")
		return err
	}))
	require.Equal(t, 1, n)
}
