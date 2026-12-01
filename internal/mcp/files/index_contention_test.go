package files

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type admissionTestLock func(context.Context, *sql.DB, bool, string, func(*sql.Tx) error) error

func (f admissionTestLock) WithTenantLock(ctx context.Context, db *sql.DB, pg bool, tenant string, fn func(*sql.Tx) error) error {
	return f(ctx, db, pg, tenant, fn)
}

func TestIndexContentionSQLite(t *testing.T) {
	runIndexContention(t, newOverlayFixture(t).svc)
}

func TestIndexContentionPostgres(t *testing.T) {
	runIndexContention(t, newPostgresViewService(t))
}

func runIndexContention(t *testing.T, svc *Service) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	svc.clock = func() time.Time { return now }
	svc.settings.Index.RetryMax = 2
	svc.settings.Index.RetryBackoff = time.Second
	worker := svc.NewIndexWorker()
	const tenant = "contention-test"
	const project = "alpha"
	const path = "/deleted.md"
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := svc.db.ExecContext(ctx, rebindSQL(q, svc.isPostgres), args...)
		require.NoError(t, err)
	}
	exec("INSERT INTO mcp_file_index_jobs (apikey_hash, project, file_path, operation, file_updated_at, status, retry_count, available_at, created_at, updated_at, system_owner) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')",
		tenant, project, path, indexOperationDelete, now, indexStatusPending, 0, now, now, now)
	exec("INSERT INTO mcp_file_chunks (apikey_hash, project, file_path, chunk_index, start_byte, end_byte, chunk_content, content_hash, file_content_hash, created_at, updated_at, system_owner) VALUES (?, ?, ?, 0, 0, 1, 'x', 'chunk', 'file', ?, ?, '')",
		tenant, project, path, now, now)
	claim := func() FileIndexJob {
		t.Helper()
		jobs, err := worker.claimJobs(ctx)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		return jobs[0]
	}
	state := func(want string, wantRetries int) {
		t.Helper()
		var status string
		var retries int
		var available, updated time.Time
		require.NoError(t, svc.db.QueryRowContext(ctx, "SELECT status, retry_count, available_at, updated_at FROM mcp_file_index_jobs").Scan(&status, &retries, &available, &updated))
		require.Equal(t, want, status)
		require.Equal(t, wantRetries, retries)
		require.True(t, updated.Equal(now))
		if want == indexStatusPending {
			require.True(t, available.After(now))
			now = available
		}
	}
	chunks := func(want int) {
		t.Helper()
		var count int
		require.NoError(t, svc.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mcp_file_chunks").Scan(&count))
		require.Equal(t, want, count)
	}
	shortWait := admissionTestLock(func(ctx context.Context, db *sql.DB, pg bool, key string, fn func(*sql.Tx) error) error {
		return withTenantLockWait(ctx, db, pg, key, 100*time.Millisecond, fn)
	})
	for _, retries := range []int{0, 0, 0, svc.settings.Index.RetryMax} {
		exec("UPDATE mcp_file_index_jobs SET retry_count = ?", retries)
		job := claim()
		tx, err := svc.db.BeginTx(ctx, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback() })
		if svc.isPostgres {
			svc.lockProvider = shortWait
			_, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", tenantLockKey(tenant))
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE mcp_files SET id = id WHERE 0")
			// SQLite serializes all writes, including the queue update. Release
			// the real write lock after the admission wait expires.
			svc.lockProvider = admissionTestLock(func(ctx context.Context, db *sql.DB, pg bool, key string, fn func(*sql.Tx) error) error {
				admissionErr := shortWait(ctx, db, pg, key, fn)
				require.True(t, IsCode(admissionErr, ErrCodeResourceBusy), "%v", admissionErr)
				require.NoError(t, tx.Rollback())
				return admissionErr
			})
		}
		require.NoError(t, err)
		require.NoError(t, worker.processJob(ctx, job))
		if svc.isPostgres {
			require.NoError(t, tx.Rollback())
		}
		svc.lockProvider = DefaultLockProvider{}
		state(indexStatusPending, retries)
		chunks(1)
	}
	// Missing-file UPSERT follows the same cleanup path and completes now.
	exec("UPDATE mcp_file_index_jobs SET operation = ?", indexOperationUpsert)
	require.NoError(t, worker.processJob(ctx, claim()))
	state("done", svc.settings.Index.RetryMax)
	chunks(0)

	exec("UPDATE mcp_file_index_jobs SET status = ?, operation = ?, retry_count = 0", indexStatusPending, indexOperationDelete)
	svc.lockProvider = admissionTestLock(func(context.Context, *sql.DB, bool, string, func(*sql.Tx) error) error {
		return fmt.Errorf("genuine processing failure")
	})
	for i := 1; i <= svc.settings.Index.RetryMax; i++ {
		require.NoError(t, worker.processJob(ctx, claim()))
		state(indexStatusPending, i)
	}
	require.NoError(t, worker.processJob(ctx, claim()))
	state("failed", svc.settings.Index.RetryMax)
}
