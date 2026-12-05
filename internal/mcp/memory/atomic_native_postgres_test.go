package memory

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	mcpplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugin"
	ragplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugins/rag"
	"github.com/Laisky/laisky-blog-graphql/library/log"
)

// TestAfterTurnGuardFailureRollsBackFileIO requires guard and bytes to commit together.
func TestAfterTurnGuardFailureRollsBackFileIO(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := openMemoryReplayPostgres(t, ctx)
	fileSettings := files.LoadSettingsFromConfig()
	fileSettings.Search.Enabled = false
	fileSettings.MaxTenantBytes = 2_000_000
	fileSettings.MaxFileBytes = 1_000_000
	fileSettings.MaxPayloadBytes = 1_000_000
	fs, err := files.NewService(db, fileSettings, nil, nil, nil, log.Logger.Named("atomic_memory_test"), nil, nil)
	require.NoError(t, err)
	rag, err := ragplugin.New(fs)
	require.NoError(t, err)
	manager, err := mcpplugin.NewManager(mcpplugin.DefaultPluginRAG, rag)
	require.NoError(t, err)
	svc, err := NewService(db, manager, LoadSettingsFromConfig(), nil, nil)
	require.NoError(t, err)
	auth := files.AuthContext{APIKey: "sk-test", APIKeyHash: "hash-test", UserIdentity: "user:test"}
	req := AfterTurnRequest{
		Project: "demo", SessionID: "atomic", UserID: "user-1", TurnID: "committed",
		InputItems: newTextItems("existing input"), OutputItems: newAssistantTextItems("existing answer"),
	}
	const runtimePath = "/memory/atomic/runtime/context/current.jsonl"
	const metricsPath = "/memory/atomic/meta/metrics.json"
	require.NoError(t, svc.AfterTurn(ctx, auth, req))
	before, err := fs.Read(ctx, auth, req.Project, runtimePath, 0, -1)
	require.NoError(t, err)
	require.Contains(t, before.Content, "existing answer")
	beforeMetrics, err := fs.Read(ctx, auth, req.Project, metricsPath, 0, -1)
	require.NoError(t, err, "optional metrics still persist when there is room")
	require.NotEmpty(t, beforeMetrics.Content)
	beforeNamespace, err := fs.SnapshotAtomic(ctx, auth, req.Project, "/memory/atomic")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE FUNCTION reject_turn_completion() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		IF NEW.turn_id = 'rollback' THEN RAISE EXCEPTION 'test guard failure'; END IF;
		RETURN NEW;
	END
	$$`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TRIGGER reject_turn_completion BEFORE UPDATE ON turn_guards
		FOR EACH ROW EXECUTE FUNCTION reject_turn_completion()`)
	require.NoError(t, err)
	req.TurnID = "rollback"
	req.InputItems = newTextItems("new input")
	req.OutputItems = newAssistantTextItems("new answer")
	require.Error(t, svc.AfterTurn(ctx, auth, req))
	afterNamespace, err := fs.SnapshotAtomic(ctx, auth, req.Project, "/memory/atomic")
	require.NoError(t, err)
	require.Equal(t, beforeNamespace.Files, afterNamespace.Files, "all files and versions in the failed turn must roll back")
	require.NoError(t, fs.ValidateAtomicRevision(ctx, auth, req.Project, "/memory/atomic", beforeNamespace.Revision))
	var guardCount int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM turn_guards WHERE turn_id = $1", req.TurnID).Scan(&guardCount))
	require.Zero(t, guardCount, "the guard transaction rolled back")
	after, err := fs.Read(ctx, auth, req.Project, runtimePath, 0, -1)
	require.NoError(t, err)
	require.Equal(t, before, after, "failed AfterTurn must not commit any runtime data or advance its version")
	afterMetrics, err := fs.Read(ctx, auth, req.Project, metricsPath, 0, -1)
	require.NoError(t, err)
	require.Equal(t, beforeMetrics, afterMetrics, "optional metrics must roll back with a failed required commit")

	_, err = db.ExecContext(ctx, "DROP TRIGGER reject_turn_completion ON turn_guards")
	require.NoError(t, err)
	require.NoError(t, svc.AfterTurn(ctx, auth, req))
	green, err := fs.Read(ctx, auth, req.Project, runtimePath, 0, -1)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(green.Content, "new answer"))
	finishedMetrics, err := fs.Read(ctx, auth, req.Project, metricsPath, 0, -1)
	require.NoError(t, err)
	require.NotEqual(t, beforeMetrics.Version, finishedMetrics.Version)
	require.NoError(t, svc.AfterTurn(ctx, auth, req))
	replay, err := fs.Read(ctx, auth, req.Project, runtimePath, 0, -1)
	require.NoError(t, err)
	require.Equal(t, green, replay)
	replayedMetrics, err := fs.Read(ctx, auth, req.Project, metricsPath, 0, -1)
	require.NoError(t, err)
	require.Equal(t, finishedMetrics, replayedMetrics, "replaying completed work must not record telemetry again")
}
