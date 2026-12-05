package mcp

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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
	_, makeSDK, audit := newAtomicMCPFixture(t, true)
	ctx := t.Context()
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
	require.Equal(t, before.Files, after.Files, "quota must reject every file before any commit")
	require.NoError(t, store.CommitAtomic(ctx, project, root, before.Revision, rand.Text(), nil), "rejected work must not change the earlier namespace revision")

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
	var metricsFound bool
	for _, file := range snapshot.Files {
		body, version, err := store.ReadVersion(ctx, project, file.Path, 0, -1)
		require.NoError(t, err)
		require.Equal(t, file.Version, version)
		if strings.HasSuffix(file.Path, "/metrics.json") {
			metricsFound = true
		}
		if strings.Contains(body, "atomic-memory-canary") {
			require.Equal(t, 1, strings.Count(body, "atomic-memory-canary"), file.Path)
			matches++
		}
	}
	require.Positive(t, matches)
	require.True(t, metricsFound, "the atomic turn must keep optional metrics when quota permits")
	journal, err := store.Stat(ctx, project, "/.memory-txn")
	require.NoError(t, err)
	require.False(t, journal.Exists, "native commits must not publish a legacy client journal")
	assertAtomicCommitAuditRedaction(t, audit)

	file := snapshot.Files[0]
	require.NoError(t, store.DeleteVersion(ctx, project, file.Path, file.Version))
	require.ErrorIs(t, store.CommitAtomic(ctx, project, root, snapshot.Revision, rand.Text(),
		[]sdkfiles.AtomicMutation{{Path: file.Path, Operation: "truncate", Content: "stale"}}), sdkfiles.ErrVersionConflict)
	info, err := store.Stat(ctx, project, file.Path)
	require.NoError(t, err)
	require.False(t, info.Exists)
}

func assertAtomicCommitAuditRedaction(t *testing.T, audit *behaviorRecorder) {
	t.Helper()
	audit.mu.Lock()
	defer audit.mu.Unlock()
	var commits int
	for _, record := range audit.records {
		if record.ToolName != "file_commit_atomic" {
			continue
		}
		commits++
		require.NotContains(t, record.Parameters, "operations")
	}
	require.Positive(t, commits, "test must inspect actual commit audit records")
}

func newAtomicMCPFixture(t testing.TB, atomic bool) (*files.Service, func(string) (*sdkfiles.MCPStorage, *lostAtomicResponse), *behaviorRecorder) {
	t.Helper()
	ctx := t.Context()
	dsn := os.Getenv("FILEIO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set FILEIO_TEST_POSTGRES_DSN for real FileIO integration")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = admin.Close() })
	_, err = admin.ExecContext(ctx, "CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public")
	require.NoError(t, err)
	var nonce [12]byte
	_, err = rand.Read(nonce[:])
	require.NoError(t, err)
	schema := "fileio_atomic_mcp_" + hex.EncodeToString(nonce[:])
	_, err = admin.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); require.NoError(t, err) })
	cfg.RuntimeParams["search_path"] = schema + ",public"
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })

	settings := files.LoadSettingsFromConfig()
	settings.Search.Enabled = false
	settings.Index.FileSummary.Enabled = false
	settings.Security.EncryptionKEKs = map[uint16]string{1: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="}
	settings.MaxPayloadBytes = 1 << 20
	settings.MaxFileBytes = 1 << 20
	settings.MaxTenantBytes = 64 << 10
	service, err := files.NewService(db, settings, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	adapter, err := ragplugin.New(service)
	require.NoError(t, err)
	audit := &behaviorRecorder{}
	options := []ServerOption{WithAuthenticator(authtest.NewAcceptAll())}
	if atomic {
		options = append(options, WithAtomicFileService(service))
	}
	s, err := NewServer(nil, nil, nil, nil, rag.Settings{}, adapter, nil, nil, audit,
		ToolsSettings{FileIOEnabled: true}, logSDK.Shared, options...)
	require.NoError(t, err)
	s.billingReporter = nil // No external billing calls from this disposable integration fixture.
	server := httptest.NewServer(s.Handler())
	t.Cleanup(server.Close)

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
	return service, makeSDK, audit
}

// TestSDKQuotaRefusalLeavesNoPartialTurn exercises the real memory callback,
// not just hand-written FileIO batches. The reviewed client protocol can be
// selected for the red probe by setting FILEIO_TEST_LEGACY_REPRO.
func TestSDKQuotaRefusalLeavesNoPartialTurn(t *testing.T) {
	service, makeSDK, _ := newAtomicMCPFixture(t, os.Getenv("FILEIO_TEST_LEGACY_REPRO") == "")
	ctx := t.Context()
	const key, project, session = "sk-quota-sdk", "quota-fixture", "session"
	const root = "/memory/" + session
	caller, _ := makeSDK(key)
	auth, _ := files.AuthFromVerified(authtest.Verified(key))
	_, err := service.Write(ctx, auth, project, "/filler", strings.Repeat("f", 56<<10), "utf-8", 0, files.WriteModeTruncate)
	require.NoError(t, err)
	turn := sdkmemory.AfterTurnInput{Project: project, SessionID: session, TurnID: "rejected", UserID: "user",
		InputItems: []sdkmemory.ResponseItem{{Type: "message", Role: "user", Content: []sdkmemory.ResponseContentPart{{Type: "input_text", Text: strings.Repeat("data", 550)}}}},
	}
	engine, err := sdkmemory.NewEngine(caller, sdkmemory.Config{})
	require.NoError(t, err)
	err = engine.AfterTurn(ctx, turn)
	require.Error(t, err)
	snapshot, err := service.SnapshotAtomic(ctx, auth, project, root)
	require.NoError(t, err)
	journal, err := caller.Stat(ctx, project, "/.memory-txn")
	require.NoError(t, err)
	require.Empty(t, snapshot.Files, "a quota rejection must not leave a partial memory turn (journal present: %v)", journal.Exists)
	require.False(t, journal.Exists, "a quota rejection must not publish any SDK journal")
	_, err = service.Delete(ctx, auth, project, "/filler", false)
	require.NoError(t, err)
	require.NoError(t, engine.AfterTurn(ctx, turn))
}

// TestOrdinarySessionDeleteRejectsStaleSDKTurn pauses the memory attempt
// at its commit boundary, performs a real ordinary FileIO session deletion,
// and then lets the attempt proceed without sleeps.
func TestOrdinarySessionDeleteRejectsStaleSDKTurn(t *testing.T) {
	legacy := os.Getenv("FILEIO_TEST_LEGACY_REPRO") != ""
	service, makeSDK, _ := newAtomicMCPFixture(t, !legacy)
	ctx := t.Context()
	const key, project, session = "sk-delete-sdk", "deletion-fixture", "session"
	const root = "/memory/" + session
	caller, transport := makeSDK(key)
	auth, _ := files.AuthFromVerified(authtest.Verified(key))
	engine, err := sdkmemory.NewEngine(caller, sdkmemory.Config{})
	require.NoError(t, err)
	newTurn := func(id string) sdkmemory.AfterTurnInput {
		return sdkmemory.AfterTurnInput{Project: project, SessionID: session, TurnID: id, UserID: "user",
			InputItems: []sdkmemory.ResponseItem{{Type: "message", Role: "user", Content: []sdkmemory.ResponseContentPart{{Type: "input_text", Text: id}}}},
		}
	}
	require.NoError(t, engine.AfterTurn(ctx, newTurn("initial-turn")))
	fired := false
	transport.barrier = func() {
		fired = true
		_, deleteErr := service.Delete(ctx, auth, project, root, true)
		require.NoError(t, deleteErr)
		empty, checkErr := service.SnapshotAtomic(ctx, auth, project, root)
		require.NoError(t, checkErr)
		require.Empty(t, empty.Files)
	}
	err = engine.AfterTurn(ctx, newTurn("stale-turn"))
	require.True(t, fired)
	after, checkErr := service.SnapshotAtomic(ctx, auth, project, root)
	require.NoError(t, checkErr)
	require.Empty(t, after.Files, "a stale turn must not recreate deleted session files")
	require.ErrorIs(t, err, sdkfiles.ErrVersionConflict)
}

// lostAtomicResponse lets PostgreSQL complete the request, then drops exactly
// one acknowledgement. The retry must reach the durable same-ID receipt.
type lostAtomicResponse struct {
	client         *http.Client
	loseNext, lost bool
	barrier        func()
}

func (transport *lostAtomicResponse) Do(req *http.Request) (*http.Response, error) {
	var isAtomicCommit, isLegacyPublication bool
	if (transport.loseNext || transport.barrier != nil) && req.GetBody != nil {
		body, err := req.GetBody()
		if err == nil {
			var call struct {
				Params struct {
					Name      string `json:"name"`
					Arguments struct {
						Path, Content string
						Operations    []json.RawMessage `json:"operations"`
					} `json:"arguments"`
				} `json:"params"`
			}
			_ = json.NewDecoder(body).Decode(&call)
			_ = body.Close()
			isAtomicCommit = call.Params.Name == "file_commit_atomic" && len(call.Params.Arguments.Operations) > 0
			isLegacyPublication = call.Params.Name == "file_write" &&
				strings.HasPrefix(call.Params.Arguments.Path, "/.memory-txn/") &&
				strings.Contains(call.Params.Arguments.Content, `"state":"committed"`)
		}
	}
	if isAtomicCommit && transport.barrier != nil {
		barrier := transport.barrier
		transport.barrier = nil
		barrier()
	}
	out, err := transport.client.Do(req)
	if err == nil && isLegacyPublication && transport.barrier != nil {
		barrier := transport.barrier
		transport.barrier = nil
		barrier()
	}
	if err == nil && isAtomicCommit && transport.loseNext {
		_, _ = io.Copy(io.Discard, out.Body)
		_ = out.Body.Close()
		transport.loseNext, transport.lost = false, true
		return nil, io.ErrUnexpectedEOF
	}
	return out, err
}
