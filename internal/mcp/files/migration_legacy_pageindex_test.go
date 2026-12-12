package files

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLegacyPageIndexDataSurvivesStartup checks fresh and previously upgraded SQLite installations.
func TestLegacyPageIndexDataSurvivesStartup(t *testing.T) {
	testLegacyPageIndexDataSurvivesStartup(t, newTestService(t, versionsTestSettings(), nil))
}

// TestLegacyPageIndexDataSurvivesPostgresStartup checks the same contract in an isolated PostgreSQL schema.
func TestLegacyPageIndexDataSurvivesPostgresStartup(t *testing.T) {
	testLegacyPageIndexDataSurvivesStartup(t, newPostgresOverlayFixture(t).svc)
}

func testLegacyPageIndexDataSurvivesStartup(t *testing.T, svc *Service) {
	t.Helper()
	ctx := t.Context()
	db := svc.db
	// Fresh installs and restarts at step 3 need no private index metadata.
	tableQuery := "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'mcp_pageindex_tenants'"
	if svc.isPostgres {
		tableQuery = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'mcp_pageindex_tenants'"
	}
	require.NoError(t, RunMigrations(ctx, db, nil))
	var tables int
	require.NoError(t, db.QueryRowContext(ctx, tableQuery).Scan(&tables))
	require.Zero(t, tables)
	version, err := readFileMigrationVersion(ctx, db, svc.isPostgres, false)
	require.NoError(t, err)
	require.EqualValues(t, 3, version)

	// Simulate an installation that previously completed the retired step.
	const key = "tenant-1b1c15fad55a93ef8ece9fe8922a3422829857b2c786e66ba2e847f0a768a9a0"
	const catalog = "/pageindex/index.json"
	owner := AuthContext{APIKeyHash: "system:pageindex"}
	private := contextWithSystemOwner(ctx, "pageindex")
	written, err := svc.WriteWith(private, owner, key, catalog, "legacy catalog", encodingUTF8, 0, WriteModeTruncate,
		WriteOpts{SystemOwner: "pageindex", SkipRAGIndex: true})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "CREATE TABLE mcp_pageindex_tenants (storage_project TEXT PRIMARY KEY, tenant TEXT NOT NULL)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, rebindSQL("INSERT INTO mcp_pageindex_tenants VALUES (?, 'alpha')", svc.isPostgres), key)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO mcp_file_schema_migrations (version) VALUES (4)")
	require.NoError(t, err)
	user := AuthContext{APIKeyHash: "alpha", APIKey: "fixture", UserIdentity: "user:fixture"}
	for _, content := range []string{"original", "updated"} {
		_, err = svc.Write(ctx, user, "project", "/note.txt", content, encodingUTF8, 0, WriteModeTruncate)
		require.NoError(t, err)
	}

	require.NoError(t, RunMigrations(ctx, db, nil))
	version, err = readFileMigrationVersion(ctx, db, svc.isPostgres, false)
	require.NoError(t, err)
	require.EqualValues(t, 4, version)
	var tenant string
	require.NoError(t, db.QueryRowContext(ctx, rebindSQL("SELECT tenant FROM mcp_pageindex_tenants WHERE storage_project = ?", svc.isPostgres), key).Scan(&tenant))
	require.Equal(t, "alpha", tenant)
	legacy, err := svc.Read(private, owner, key, catalog, 0, -1)
	require.NoError(t, err)
	require.Equal(t, written.Version, legacy.Version)
	require.Equal(t, "legacy catalog", legacy.Content)
	// Keep the storage identity constant to isolate the owner predicate.
	listed, err := svc.List(ctx, owner, key, "", 8, 100)
	require.NoError(t, err)
	require.Empty(t, listed.Entries)
	history, err := svc.ListVersions(ctx, user, "project", "/note.txt")
	require.NoError(t, err)
	require.NotEmpty(t, history)
	snapshot, err := svc.ReadVersion(ctx, user, "project", "/note.txt", history[0].ID)
	require.NoError(t, err)
	require.Equal(t, "original", string(snapshot.Content))
	_, err = svc.Write(ctx, user, "project", "/note.txt", "after restart", encodingUTF8, 0, WriteModeTruncate)
	require.NoError(t, err)
	current, err := svc.Read(ctx, user, "project", "/note.txt", 0, -1)
	require.NoError(t, err)
	require.Equal(t, "after restart", current.Content)
}
