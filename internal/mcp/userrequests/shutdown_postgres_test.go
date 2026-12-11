package userrequests

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/askuser"
)

// shutdownBudget is what one stalled background sweep may add to shutdown.
// b1 allows 30 s in total and HTTP draining alone may take 10 s.
const shutdownBudget = 10 * time.Second

// isolatedPostgres opens a pool on a fresh schema of FILEIO_TEST_POSTGRES_DSN, or skips.
// It returns the pool, an administrative pool on the same database and the
// application_name that identifies the pool's backend sessions.
func isolatedPostgres(t *testing.T) (*sql.DB, *sql.DB, string) {
	t.Helper()
	dsn := os.Getenv("FILEIO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("FILEIO_TEST_POSTGRES_DSN is not set")
	}
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })

	name := fmt.Sprintf("ur_shutdown_%d", time.Now().UnixNano())
	_, err = admin.ExecContext(t.Context(), "CREATE SCHEMA "+name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := admin.ExecContext(context.Background(), "DROP SCHEMA "+name+" CASCADE")
		require.NoError(t, dropErr)
	})

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = name
	cfg.RuntimeParams["application_name"] = name
	return stdlib.OpenDB(*cfg), admin, name
}

// lockAllTables holds ACCESS EXCLUSIVE locks on every table of schema until release is called.
func lockAllTables(t *testing.T, admin *sql.DB, schema string) func() {
	t.Helper()
	rows, err := admin.QueryContext(t.Context(), "SELECT tablename FROM pg_tables WHERE schemaname = $1", schema)
	require.NoError(t, err)
	var tables []string
	for rows.Next() {
		var table string
		require.NoError(t, rows.Scan(&table))
		tables = append(tables, schema+"."+table)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, tables)

	tx, err := admin.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), "LOCK TABLE "+strings.Join(tables, ", ")+" IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	released := false
	release := func() {
		if !released {
			released = true
			require.NoError(t, tx.Rollback())
		}
	}
	t.Cleanup(release)
	return release
}

// waitForLockWait waits until a backend of application waits on a lock.
func waitForLockWait(t *testing.T, admin *sql.DB, application string) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting int
		err := admin.QueryRowContext(t.Context(),
			"SELECT count(*) FROM pg_stat_activity WHERE application_name = $1 AND wait_event_type = 'Lock'", application).Scan(&waiting)
		return err == nil && waiting > 0
	}, 10*time.Second, 20*time.Millisecond, "a background sweep must be blocked on the held lock")
}

// sessionCount returns the backend sessions application still holds.
func sessionCount(t *testing.T, admin *sql.DB, application string) int {
	t.Helper()
	var sessions int
	require.NoError(t, admin.QueryRowContext(t.Context(),
		"SELECT count(*) FROM pg_stat_activity WHERE application_name = $1", application).Scan(&sessions))
	return sessions
}

// noopObjects is an object store that never fails.
type noopObjects struct{}

func (noopObjects) PutImage(context.Context, *askuser.AuthorizationContext, UploadedImage) error {
	return nil
}
func (noopObjects) DeleteImage(context.Context, string) error { return nil }

// TestPostgresStalledBackgroundSweepsDoNotHoldShutdown cancels the workers while
// their sweep waits on a lock, then closes the pool as runAPI does on SIGTERM.
func TestPostgresStalledBackgroundSweepsDoNotHoldShutdown(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(ctx context.Context, svc *Service)
	}{
		{"retention sweep", func(ctx context.Context, svc *Service) { svc.StartRetentionWorker(ctx) }},
		{"image ref GC", func(ctx context.Context, svc *Service) { svc.StartImageGCWorker(ctx) }},
		{"image object reconciler", func(ctx context.Context, svc *Service) { svc.StartImageReconcileWorker(ctx, noopObjects{}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, admin, application := isolatedPostgres(t)
			settings := Settings{RetentionDays: 1, RetentionSweepInterval: 50 * time.Millisecond}
			settings.Images.GCSweepInterval = 50 * time.Millisecond
			settings.Images.OrphanSweepInterval = 50 * time.Millisecond
			svc, err := NewService(db, nil, nil, settings)
			require.NoError(t, err)

			release := lockAllTables(t, admin, application)
			ctx, cancel := context.WithCancel(t.Context())
			tc.start(ctx, svc)
			waitForLockWait(t, admin, application)

			start := time.Now()
			cancel()
			require.NoError(t, db.Close(), "database/sql closes idle connections without waiting for busy ones")
			// The lock is still held: only cancellation can end the stalled statement.
			ended := assert.Eventually(t, func() bool { return sessionCount(t, admin, application) == 0 },
				shutdownBudget, 50*time.Millisecond)
			elapsed := time.Since(start)
			release()
			require.True(t, ended, "the canceled sweep kept its backend session busy for more than %s", shutdownBudget)
			t.Logf("last backend session ended %s after cancellation", elapsed.Round(time.Millisecond))
		})
	}
}
