package files

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLegacyPageIndexDataSurvivesStartup verifies the retirement leaves an
// existing index private and intact while ordinary file operations still work.
func TestLegacyPageIndexDataSurvivesStartup(t *testing.T) {
	testLegacyPageIndexDataSurvivesStartup(t, newTestService(t, versionsTestSettings(), nil))
}

// TestLegacyPageIndexDataSurvivesPostgresStartup runs the same compatibility
// contract against the production database dialect in an isolated schema.
func TestLegacyPageIndexDataSurvivesPostgresStartup(t *testing.T) {
	testLegacyPageIndexDataSurvivesStartup(t, newPostgresOverlayFixture(t).svc)
}

func testLegacyPageIndexDataSurvivesStartup(t *testing.T, svc *Service) {
	t.Helper()
	ctx := t.Context()
	user := AuthContext{APIKeyHash: "legacy-user", APIKey: "legacy-fixture", UserIdentity: "user:fixture"}
	owner := AuthContext{APIKeyHash: legacyPageIndexIdentity}
	ownerCtx := contextWithSystemOwner(ctx, legacyPageIndexOwner)
	const project, userFile, catalog = "project", "/note.txt", "/pageindex/catalog.json"
	const original = "existing user contents"
	const tree = "legacy catalog contents"
	key := pageIndexStorageProject(user.APIKeyHash, project)

	_, err := svc.Write(ctx, user, project, userFile, original, encodingUTF8, 0, WriteModeTruncate)
	require.NoError(t, err)
	_, err = svc.WriteWith(ownerCtx, owner, key, catalog, tree, encodingUTF8, 0, WriteModeTruncate, WriteOpts{SystemOwner: legacyPageIndexOwner})
	require.NoError(t, err)
	// Seed the starting checkpoint of an older installation.
	_, err = svc.db.ExecContext(ctx, "UPDATE mcp_file_schema_migrations SET version = 3")
	require.NoError(t, err)
	require.NoError(t, RunMigrations(ctx, svc.db, nil))
	require.NoError(t, RunMigrations(ctx, svc.db, nil))

	var ownerKey string
	require.NoError(t, svc.db.QueryRowContext(ctx, rebindSQL("SELECT tenant FROM mcp_pageindex_tenants WHERE storage_project = ?", svc.isPostgres), key).Scan(&ownerKey))
	require.Equal(t, user.APIKeyHash, ownerKey)
	legacy, err := svc.Read(ownerCtx, owner, key, catalog, 0, -1)
	require.NoError(t, err)
	require.Equal(t, tree, legacy.Content)
	listed, err := svc.List(ctx, user, key, "", 8, 100)
	require.NoError(t, err)
	require.Empty(t, listed.Entries)
	before, err := svc.Read(ctx, user, project, userFile, 0, -1)
	require.NoError(t, err)
	require.Equal(t, original, before.Content)
	_, err = svc.Write(ctx, user, project, userFile, "updated", encodingUTF8, 0, WriteModeTruncate)
	require.NoError(t, err)
	after, err := svc.Read(ctx, user, project, userFile, 0, -1)
	require.NoError(t, err)
	require.Equal(t, "updated", after.Content)
}
