package files

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFileWriteWaitsForShortTenantContentionPostgres(t *testing.T) {
	testFileWriteWaitsForShortTenantContention(t, newPostgresViewService(t))
}

func TestFileWriteWaitsForShortTenantContentionSQLite(t *testing.T) {
	testFileWriteWaitsForShortTenantContention(t, newOverlayFixture(t).svc)
}

func testFileWriteWaitsForShortTenantContention(t *testing.T, svc *Service) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	auth := AuthContext{APIKeyHash: t.Name(), APIKey: "test-key", UserIdentity: "test-user"}
	tx, err := svc.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	if svc.isPostgres {
		_, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", tenantLockKey(auth.APIKeyHash))
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE mcp_files SET id = id WHERE 0")
	}
	require.NoError(t, err)
	released := make(chan error, 1)
	timer := time.AfterFunc(200*time.Millisecond, func() { released <- tx.Commit() })
	defer timer.Stop()
	_, err = svc.Write(ctx, auth, "other-project", "/waiting.txt", "once", "utf-8", 0, WriteModeAppend)
	require.NoError(t, err, "a short-lived lock must not cause an immediate RESOURCE_BUSY")
	require.NoError(t, <-released)
	result, err := svc.Read(ctx, auth, "other-project", "/waiting.txt", 0, -1)
	require.NoError(t, err)
	require.Equal(t, "once", result.Content)
}
