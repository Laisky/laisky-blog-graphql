package memory

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	mcpplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugin"
	ragplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugins/rag"
)

// TestPostgresAfterTurnReplayPreservesCommittedBytes checks normal turn replay
// through the same memory lifecycle and FileIO implementation used by MCP.
func TestPostgresAfterTurnReplayPreservesCommittedBytes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := openMemoryReplayPostgres(t, ctx)

	settings := files.LoadSettingsFromConfig()
	settings.Search.Enabled = false
	settings.MaxProjectBytes = 2_000_000
	settings.MaxFileBytes = 1_000_000
	settings.MaxPayloadBytes = 1_000_000
	settings.Index.FileSummary.Enabled = false
	fs, err := files.NewService(db, settings, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	plugin, err := ragplugin.New(fs)
	require.NoError(t, err)
	manager, err := mcpplugin.NewManager(mcpplugin.DefaultPluginRAG, plugin)
	require.NoError(t, err)
	memorySettings := LoadSettingsFromConfig()
	memorySettings.Heuristic.Enabled = false
	svc, err := NewService(db, manager, memorySettings, nil, nil)
	require.NoError(t, err)

	auth := files.AuthContext{
		APIKeyHash:   fmt.Sprintf("replay-test-%d", time.Now().UnixNano()),
		UserIdentity: "user:test",
	}
	req := AfterTurnRequest{
		Project: "demo", SessionID: "replay", UserID: "user", TurnID: "first",
		InputItems: newTextItems("existing input"), OutputItems: newAssistantTextItems("existing answer"),
	}
	const runtimePath = "/memory/replay/runtime/context/current.jsonl"
	require.NoError(t, svc.AfterTurn(ctx, auth, req))
	before, err := fs.Read(ctx, auth, req.Project, runtimePath, 0, -1)
	require.NoError(t, err)
	require.Contains(t, before.Content, "existing answer")

	req.OutputItems = newAssistantTextItems("different replay answer")
	require.NoError(t, svc.AfterTurn(ctx, auth, req))
	after, err := fs.Read(ctx, auth, req.Project, runtimePath, 0, -1)
	require.NoError(t, err)
	require.Equal(t, before, after)
	var guardCount int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM turn_guards WHERE api_key_hash = $1 AND status = $2", auth.APIKeyHash, turnGuardStatusDone).Scan(&guardCount))
	require.Equal(t, 1, guardCount)

	// Existing processing rows keep the established retry and recovery behavior.
	req.TurnID = "independent"
	req.OutputItems = newAssistantTextItems("recovered answer")
	now := time.Now().UTC()
	_, err = db.ExecContext(ctx, "INSERT INTO turn_guards (api_key_hash, project, session_id, turn_id, status, updated_at, created_at) VALUES ($1, $2, $3, $4, $5, $6, $6)",
		auth.APIKeyHash, req.Project, req.SessionID, req.TurnID, turnGuardStatusProcessing, now)
	require.NoError(t, err)
	busy := svc.AfterTurn(ctx, auth, req)
	if typed, ok := AsError(busy); ok {
		require.Equal(t, ErrCodeResourceBusy, typed.Code)
	} else {
		require.True(t, files.IsCode(busy, files.ErrCodeResourceBusy), "%v", busy)
	}
	stillBefore, err := fs.Read(ctx, auth, req.Project, runtimePath, 0, -1)
	require.NoError(t, err)
	require.Equal(t, before, stillBefore)

	_, err = db.ExecContext(ctx, "UPDATE turn_guards SET updated_at = $1 WHERE api_key_hash = $2 AND turn_id = $3",
		now.Add(-3*time.Minute), auth.APIKeyHash, req.TurnID)
	require.NoError(t, err)
	require.NoError(t, svc.AfterTurn(ctx, auth, req))
	recovered, err := fs.Read(ctx, auth, req.Project, runtimePath, 0, -1)
	require.NoError(t, err)
	require.Contains(t, recovered.Content, "existing answer")
	require.Contains(t, recovered.Content, "recovered answer")
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM turn_guards WHERE api_key_hash = $1 AND status = $2", auth.APIKeyHash, turnGuardStatusDone).Scan(&guardCount))
	require.Equal(t, 2, guardCount)
}

// openMemoryReplayPostgres returns a client on a fresh private schema in a
// disposable test database, preventing interference with other FileIO suites.
func openMemoryReplayPostgres(t *testing.T, ctx context.Context) *sql.DB {
	t.Helper()
	dsn := os.Getenv("FILEIO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("FILEIO_TEST_POSTGRES_DSN is not set")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	_, err = admin.ExecContext(ctx, "CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public")
	require.NoError(t, err)
	var nonce [12]byte
	_, err = rand.Read(nonce[:])
	require.NoError(t, err)
	schema := pgx.Identifier{"memory_replay_" + hex.EncodeToString(nonce[:])}.Sanitize()
	_, err = admin.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	cfg.RuntimeParams["search_path"] = schema + ",public"
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.PingContext(ctx))
	return db
}
