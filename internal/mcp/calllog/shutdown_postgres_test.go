package calllog

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// TestPostgresStalledCallLogWriteDoesNotBlockPoolClose records an invocation
// whose request was already canceled while the table is locked, then closes the
// pool as runAPI does on shutdown. pgxpool.Close waits for every acquired
// connection, so an unbounded detached write would block process exit.
func TestPostgresStalledCallLogWriteDoesNotBlockPoolClose(t *testing.T) {
	dsn := os.Getenv("FILEIO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("FILEIO_TEST_POSTGRES_DSN is not set")
	}
	admin, err := pgxpool.New(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("calllog_shutdown_%d", time.Now().UnixNano())
	_, err = admin.Exec(t.Context(), "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, dropErr)
	})

	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	svc, err := NewService(pool, nil, nil)
	require.NoError(t, err)

	tx, err := admin.Begin(t.Context())
	require.NoError(t, err)
	released := false
	release := func() {
		if !released {
			released = true
			require.NoError(t, tx.Rollback(context.Background()))
		}
	}
	t.Cleanup(release)
	_, err = tx.Exec(t.Context(), "LOCK TABLE "+schema+".mcp_call_logs IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)

	requestCtx, cancelRequest := context.WithCancel(t.Context())
	cancelRequest() // The client is gone; the audit row must still be attempted.
	recorded := make(chan error, 1)
	go func() {
		recorded <- svc.Record(requestCtx, RecordInput{ToolName: "file_write", APIKey: "sk-shutdown-test"})
	}()
	require.Eventually(t, func() bool { return pool.Stat().AcquiredConns() == 1 }, 5*time.Second, 10*time.Millisecond)

	start := time.Now()
	closed := make(chan struct{})
	go func() { pool.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(2 * callLogWriteTimeout):
		release()
		<-closed
		require.FailNowf(t, "pool close waited for the stalled audit write",
			"blocked for %s while the lock was held", time.Since(start).Round(time.Millisecond))
	}
	release()
	require.ErrorIs(t, <-recorded, context.DeadlineExceeded, "the abandoned write reports why it was not stored")
	require.LessOrEqual(t, time.Since(start), 2*callLogWriteTimeout)
	t.Logf("pool closed %s after shutdown began", time.Since(start).Round(time.Millisecond))
}
