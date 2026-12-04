package mcp

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	sdkfiles "github.com/Laisky/go-utils/v6/agents/files"
	sdkmemory "github.com/Laisky/go-utils/v6/agents/memory"
	logSDK "github.com/Laisky/go-utils/v6/log"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/auth/authtest"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	ragplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugins/rag"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/rag"
)

// TestAtomicFileIOSDKPostgres executes the public SDK over real MCP transport
// with a real PostgreSQL store. No test bypasses tool auth or DB admission.
func TestAtomicFileIOSDKPostgres(t *testing.T) {
	ctx := t.Context()
	dsn := os.Getenv("FILEIO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set FILEIO_TEST_POSTGRES_DSN for real FileIO integration")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	admin := stdlib.OpenDB(*cfg)
	defer admin.Close()
	_, err = admin.ExecContext(ctx, "CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public")
	require.NoError(t, err)
	var nonce [12]byte
	_, err = rand.Read(nonce[:])
	require.NoError(t, err)
	schema := "fileio_atomic_mcp_" + hex.EncodeToString(nonce[:])
	_, err = admin.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	defer func() { _, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); require.NoError(t, err) }()
	cfg.RuntimeParams["search_path"] = schema + ",public"
	db := stdlib.OpenDB(*cfg)
	defer db.Close()

	settings := files.LoadSettingsFromConfig()
	settings.Search.Enabled = false
	settings.Index.FileSummary.Enabled = false
	settings.Security.EncryptionKEKs = map[uint16]string{1: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="}
	settings.MaxPayloadBytes = 1 << 20
	settings.MaxFileBytes = 1 << 20
	settings.MaxProjectBytes = 64 << 10
	service, err := files.NewService(db, settings, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	adapter, err := ragplugin.New(service)
	require.NoError(t, err)
	audit := &behaviorRecorder{}
	s, err := NewServer(nil, nil, nil, nil, rag.Settings{}, adapter, nil, nil, audit,
		ToolsSettings{FileIOEnabled: true}, logSDK.Shared, WithAtomicFileService(service), WithAuthenticator(authtest.NewAcceptAll()))
	require.NoError(t, err)
	server := httptest.NewServer(s.Handler())
	defer server.Close()

	makeSDK := func(key string) (*sdkfiles.MCPStorage, *lostAtomicResponse) {
		httpClient := &lostAtomicResponse{client: server.Client()}
		client, err := sdkfiles.NewMCPClient(sdkfiles.MCPClientConfig{
			Endpoint: server.URL + "/mcp/", APIKey: key, Client: httpClient, AllowInsecureHTTP: true,
		})
		require.NoError(t, err)
		store, err := sdkfiles.NewMCPStorage(sdkfiles.MCPStorageConfig{Caller: client, RetryDelays: []time.Duration{time.Millisecond}})
		require.NoError(t, err)
		return store, httpClient
	}
	const project, root = "atomic-fixture", "/memory/session"
	store, transport := makeSDK("sk-fileio-atomic-one")
	peer, _ := makeSDK("sk-fileio-atomic-two")
	before, err := store.SnapshotAtomic(ctx, project, root)
	require.NoError(t, err)
	require.Empty(t, before.Files)
	foreign, err := peer.SnapshotAtomic(ctx, project, root)
	require.NoError(t, err)
	require.NotEqual(t, before.Revision, foreign.Revision)
	require.ErrorIs(t, peer.CommitAtomic(ctx, project, root, before.Revision, rand.Text(),
		[]sdkfiles.AtomicMutation{{Path: root + "/foreign", Operation: "truncate", Content: "foreign-canary"}}), sdkfiles.ErrVersionConflict)

	tooBig := strings.Repeat("x", 48<<10)
	err = store.CommitAtomic(ctx, project, root, before.Revision, rand.Text(), []sdkfiles.AtomicMutation{
		{Path: root + "/a", Operation: "truncate", Content: tooBig}, {Path: root + "/b", Operation: "truncate", Content: tooBig},
	})
	var quota *sdkfiles.ToolError
	require.ErrorAs(t, err, &quota)
	require.Equal(t, sdkfiles.ErrorCodeQuotaExceeded, quota.Code)
	require.NotErrorIs(t, err, sdkfiles.ErrOutcomeUnknown)
	after, err := store.SnapshotAtomic(ctx, project, root)
	require.NoError(t, err)
	require.Equal(t, before, after, "quota must reject every file before any commit")

	engine, err := sdkmemory.NewEngine(store, sdkmemory.Config{})
	require.NoError(t, err)
	transport.loseNext = true
	turn := sdkmemory.AfterTurnInput{Project: project, SessionID: "session", TurnID: "turn-1", UserID: "user-1",
		InputItems: []sdkmemory.ResponseItem{{Type: "message", Role: "user", Content: []sdkmemory.ResponseContentPart{{Type: "input_text", Text: "atomic-memory-canary"}}}},
	}
	require.NoError(t, engine.AfterTurn(ctx, turn))
	require.True(t, transport.lost)
	snapshot, err := store.SnapshotAtomic(ctx, project, root)
	require.NoError(t, err)
	require.Greater(t, len(snapshot.Files), 1)
	matches := 0
	for _, file := range snapshot.Files {
		body, version, err := store.ReadVersion(ctx, project, file.Path, 0, -1)
		require.NoError(t, err)
		require.Equal(t, file.Version, version)
		if strings.Contains(body, "atomic-memory-canary") {
			require.Equal(t, 1, strings.Count(body, "atomic-memory-canary"), file.Path)
			matches++
		}
	}
	require.Positive(t, matches)
	journal, err := store.Stat(ctx, project, "/.memory-txn")
	require.NoError(t, err)
	require.False(t, journal.Exists, "native commits must not publish a legacy client journal")
	require.NotContains(t, audit.last().Parameters, "operations")

	file := snapshot.Files[0]
	require.NoError(t, store.DeleteVersion(ctx, project, file.Path, file.Version))
	require.ErrorIs(t, store.CommitAtomic(ctx, project, root, snapshot.Revision, rand.Text(),
		[]sdkfiles.AtomicMutation{{Path: file.Path, Operation: "truncate", Content: "stale"}}), sdkfiles.ErrVersionConflict)
	info, err := store.Stat(ctx, project, file.Path)
	require.NoError(t, err)
	require.False(t, info.Exists)
}

// lostAtomicResponse lets PostgreSQL complete the request, then drops exactly
// one acknowledgement. The retry must reach the durable same-ID receipt.
type lostAtomicResponse struct {
	client         *http.Client
	loseNext, lost bool
}

func (transport *lostAtomicResponse) Do(req *http.Request) (*http.Response, error) {
	var isAtomicCommit bool
	if transport.loseNext && req.GetBody != nil {
		body, err := req.GetBody()
		if err == nil {
			raw, _ := io.ReadAll(body)
			_ = body.Close()
			isAtomicCommit = strings.Contains(string(raw), `"name":"file_commit_atomic"`)
		}
	}
	out, err := transport.client.Do(req)
	if err == nil && isAtomicCommit {
		_, _ = io.Copy(io.Discard, out.Body)
		_ = out.Body.Close()
		transport.loseNext, transport.lost = false, true
		return nil, io.ErrUnexpectedEOF
	}
	return out, err
}
