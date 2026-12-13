package mcp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	glog "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/askuser"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/auth/authtest"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	mcpmemory "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory"
	ragplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugins/rag"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/rag"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/userrequests"
	"github.com/Laisky/laisky-blog-graphql/library/billing/oneapi"
	searchlib "github.com/Laisky/laisky-blog-graphql/library/search"
)

const (
	contractKey      = "Bearer sk-mcp-contract-a"
	contractOtherKey = "Bearer sk-mcp-contract-b"
)

type contractEmbedding int

func (dimension contractEmbedding) EmbedTexts(_ context.Context, _ string, inputs []string) ([]pgvector.Vector, error) {
	result := make([]pgvector.Vector, len(inputs))
	vector := make([]float32, int(dimension))
	vector[0] = 1
	for i := range result {
		result[i] = pgvector.NewVector(vector)
	}
	return result, nil
}

type contractFixture struct {
	server *httptest.Server
	files  *files.Service
	prefs  *userrequests.Service
	ask    *askuser.Service
	audit  *behaviorRecorder
}

func newContractFixture(t testing.TB, level ...glog.Level) contractFixture {
	t.Helper()
	db, err := sql.Open("sqlite3", t.TempDir()+"/mcp.sqlite"+"?_busy_timeout=3000&_journal_mode=WAL")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	settings := files.LoadSettingsFromConfig()
	settings.Search.Enabled = true
	settings.Index.FileSummary.Enabled = false
	settings.Index.ChunkBytes = 128
	settings.Security.EncryptionKEKs = map[uint16]string{1: base64.StdEncoding.EncodeToString(make([]byte, 32))}
	credential, err := files.NewCredentialProtector(settings.Security)
	require.NoError(t, err)
	logLevel := glog.LevelError
	if len(level) > 0 {
		logLevel = level[0]
	}
	logger, err := glog.NewWithName("mcp-contract", logLevel, zap.WrapCore(func(core zapcore.Core) zapcore.Core {
		return zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(io.Discard), core)
	}))
	require.NoError(t, err)
	fileService, err := files.NewService(db, settings, contractEmbedding(2), nil, credential, nil, nil, nil)
	require.NoError(t, err)
	adapter, err := ragplugin.New(fileService)
	require.NoError(t, err)
	memorySettings := mcpmemory.LoadSettingsFromConfig()
	memorySettings.Heuristic.Enabled = false
	memory, err := mcpmemory.NewService(db, adapter, memorySettings, logger, nil)
	require.NoError(t, err)
	prefs, err := userrequests.NewService(db, logger, nil, userrequests.Settings{})
	require.NoError(t, err)
	askService, err := askuser.NewService(db, logger)
	require.NoError(t, err)
	audit := &behaviorRecorder{}
	server, err := NewServer(nil, askService, prefs, nil, rag.Settings{}, adapter, memory, nil, audit, ToolsSettings{
		AskUserEnabled: true, GetUserRequestEnabled: true, FileIOEnabled: true, MemoryEnabled: true, MCPPipeEnabled: true,
	}, logger, WithAuthenticator(authtest.NewAcceptAll()), WithFileHistoryReader(fileService))
	require.NoError(t, err)
	server.billingReporter = nil // Synthetic local keys never contact one-api.
	endpoint := httptest.NewServer(server.Handler())
	t.Cleanup(endpoint.Close)
	return contractFixture{server: endpoint, files: fileService, prefs: prefs, ask: askService, audit: audit}
}

type contractClient struct {
	base                             *httptest.Server
	authorization, protocol, session string
}

type contractResponse struct {
	status int
	header http.Header
	id     json.RawMessage
	result json.RawMessage
	fault  json.RawMessage
}

func (c contractClient) request(t testing.TB, method mcpgo.MCPMethod, params map[string]any, opts ...func(*http.Request)) contractResponse {
	t.Helper()
	requestParams := make(map[string]any, len(params)+1)
	for k, v := range params {
		requestParams[k] = v
	}
	clientInfo := map[string]string{"name": "local-mcp-contract", "version": "1"}
	if c.protocol == mcpgo.ProtocolVersion20260728 {
		requestParams["_meta"] = map[string]any{
			mcpgo.MetaKeyProtocolVersion: c.protocol, mcpgo.MetaKeyClientInfo: clientInfo,
			mcpgo.MetaKeyClientCapabilities: map[string]any{},
		}
	} else if method == mcpgo.MethodInitialize {
		requestParams["protocolVersion"], requestParams["clientInfo"], requestParams["capabilities"] = c.protocol, clientInfo, map[string]any{}
	}
	object := map[string]any{"jsonrpc": "2.0", "method": method, "params": requestParams}
	if method != mcpgo.MethodNotificationInitialized {
		object["id"] = "contract-request"
	}
	body, err := json.Marshal(object)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base.URL+"/mcp/", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	if c.authorization != "" {
		req.Header.Set("Authorization", c.authorization)
	}
	if c.protocol == mcpgo.ProtocolVersion20260728 {
		req.Header.Set(mcpgo.HeaderMethod, string(method))
		if name, ok := params["name"].(string); ok {
			req.Header.Set(mcpgo.HeaderName, name)
		}
	}
	if method != mcpgo.MethodInitialize {
		req.Header.Set(mcpgo.HeaderProtocolVersion, c.protocol)
	}
	if c.session != "" {
		req.Header.Set(mcpgo.HeaderSessionID, c.session)
	}
	for _, opt := range opts {
		opt(req)
	}
	res, err := c.base.Client().Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, res.Body.Close()) }()
	result := contractResponse{status: res.StatusCode, header: res.Header}
	if res.StatusCode != http.StatusOK {
		_, err := io.Copy(io.Discard, res.Body)
		require.NoError(t, err)
		return result
	}
	var envelope struct {
		ID     json.RawMessage
		Result json.RawMessage
		Error  json.RawMessage
	}
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		scanner := bufio.NewScanner(res.Body)
		scanner.Buffer(make([]byte, 4096), 1<<20)
		for scanner.Scan() {
			if frame, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
				require.NoError(t, json.Unmarshal([]byte(frame), &envelope))
				if len(envelope.ID) != 0 {
					break
				}
			}
		}
		require.NoError(t, scanner.Err())
	} else {
		require.NoError(t, json.NewDecoder(res.Body).Decode(&envelope))
	}
	result.id, result.result, result.fault = envelope.ID, envelope.Result, envelope.Error
	return result
}

func newContractClient(t testing.TB, server *httptest.Server, key, protocol string) contractClient {
	t.Helper()
	c := contractClient{base: server, authorization: key, protocol: protocol}
	if protocol != mcpgo.ProtocolVersion20260728 {
		res := c.request(t, mcpgo.MethodInitialize, nil)
		require.Equal(t, http.StatusOK, res.status)
		require.Empty(t, res.fault)
		c.session = res.header.Get(mcpgo.HeaderSessionID)
		require.NotEmpty(t, c.session)
		require.Equal(t, http.StatusAccepted, c.request(t, mcpgo.MethodNotificationInitialized, nil).status)
	}
	return c
}

func contractResult(t testing.TB, response contractResponse, out any) {
	t.Helper()
	require.Equal(t, http.StatusOK, response.status)
	require.Equal(t, "nosniff", response.header.Get("X-Content-Type-Options"))
	require.JSONEq(t, `"contract-request"`, string(response.id))
	require.Empty(t, response.fault)
	require.NoError(t, json.Unmarshal(response.result, out))
}

func (c contractClient) list(t testing.TB, params map[string]any, opts ...func(*http.Request)) (mcpgo.ListToolsResult, contractResponse) {
	t.Helper()
	response := c.request(t, mcpgo.MethodToolsList, params, opts...)
	var out mcpgo.ListToolsResult
	contractResult(t, response, &out)
	return out, response
}

func (c contractClient) call(t testing.TB, name string, arguments map[string]any, wantToolError bool) string {
	t.Helper()
	response := c.request(t, mcpgo.MethodToolsCall, map[string]any{"name": name, "arguments": arguments})
	var out struct {
		IsError bool
		Content []struct{ Type, Text string }
	}
	contractResult(t, response, &out)
	require.Equal(t, wantToolError, out.IsError, "%s: %s", name, response.result)
	require.NotEmpty(t, out.Content, "%s returned no content", name)
	require.Equal(t, "text", out.Content[0].Type)
	return out.Content[0].Text
}

func (c contractClient) object(t testing.TB, name string, args map[string]any) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(c.call(t, name, args, false)), &out), "tool: %s", name)
	return out
}

func contractToolNames(list mcpgo.ListToolsResult) []string {
	out := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		out = append(out, tool.Name)
	}
	return out
}

// TestMCPCatalogWireContract checks real HTTP discovery, not the SDK backend in isolation.
func TestMCPCatalogWireContract(t *testing.T) {
	f := newContractFixture(t)
	owner := mustAuthorizationContext(t, contractKey)
	_, err := f.prefs.SetDisabledTools(t.Context(), owner, []string{"file_read", "mcp_pipe"})
	require.NoError(t, err)
	for _, proto := range []string{mcpgo.ProtocolVersion20250618, mcpgo.ProtocolVersion20251125, mcpgo.ProtocolVersion20260728} {
		t.Run(proto, func(t *testing.T) {
			other := newContractClient(t, f.server, contractOtherKey, proto)
			c := newContractClient(t, f.server, contractKey, proto)
			all, response := other.list(t, nil)
			require.IsIncreasing(t, contractToolNames(all))
			require.Len(t, all.Tools, 17)
			visible, filtered := c.list(t, nil)
			expected := slices.DeleteFunc(slices.Clone(all.Tools), func(tool mcpgo.Tool) bool { return tool.Name == "file_read" || tool.Name == "mcp_pipe" })
			require.Equal(t, expected, visible.Tools, "filtering must retain unchanged schemas and order")
			require.Equal(t, response.header.Get("Content-Type"), filtered.header.Get("Content-Type"))
			if proto == mcpgo.ProtocolVersion20260728 {
				var envelope map[string]any
				contractResult(t, filtered, &envelope)
				require.Equal(t, "private", envelope["cacheScope"])
				require.Contains(t, envelope, "ttlMs")
				require.Empty(t, filtered.header.Get(mcpgo.HeaderSessionID))
			}
			anon := newContractClient(t, f.server, "", proto)
			list, _ := anon.list(t, nil)
			require.Equal(t, all.Tools, list.Tools, "anonymous callers see only the shared discovery catalog")
			denied := anon.request(t, mcpgo.MethodToolsCall, map[string]any{"name": "file_read", "arguments": map[string]any{"project": "test", "path": "/x"}})
			require.Equal(t, http.StatusUnauthorized, denied.status)
			require.Contains(t, denied.header.Get("WWW-Authenticate"), "Bearer")
			require.NotContains(t, c.call(t, "file_read", map[string]any{"project": "test", "path": "/absent"}, true), "not found:")
			require.Contains(t, c.call(t, "mcp_pipe", map[string]any{
				"steps": []map[string]any{{"id": "stat", "tool": "file_stat", "args": map[string]any{"project": "test", "path": "/absent"}}},
			}, false), "exists")
			large := map[string]any{"pad": strings.Repeat("x", 64<<10)}
			oversized, _ := c.list(t, large)
			require.Equal(t, all.Tools, oversized.Tools, "preserve the historical discovery preference size cutoff")
			// A chunked body must follow actual byte count, not Content-Length.
			chunked, _ := c.list(t, nil, func(req *http.Request) { req.ContentLength = -1 })
			require.Equal(t, expected, chunked.Tools)
		})
	}
}

// BenchmarkMCPDiscoveryWire exercises the local TCP path with a 17-tool catalog and real preferences.
func BenchmarkMCPDiscoveryWire(b *testing.B) {
	for _, level := range []glog.Level{glog.LevelInfo, glog.LevelError} {
		for _, scenario := range []string{"default", "filtered", "file_stat"} {
			b.Run(string(level)+"/"+scenario, func(b *testing.B) {
				f := newContractFixture(b, level)
				c := newContractClient(b, f.server, contractKey, mcpgo.ProtocolVersion20260728)
				want := 17
				if scenario == "filtered" {
					owner := askuser.FromSharedContext(authtest.Verified(contractKey))
					_, err := f.prefs.SetDisabledTools(b.Context(), owner, []string{"file_read", "mcp_pipe"})
					require.NoError(b, err)
					want = 15
				}
				args := map[string]any{"project": "bench", "path": "/absent"}
				b.ReportAllocs()
				for b.Loop() {
					if scenario == "file_stat" {
						require.Equal(b, false, c.object(b, scenario, args)["exists"])
						continue
					}
					list, _ := c.list(b, nil)
					require.Len(b, list.Tools, want)
				}
			})
		}
	}
}

// TestMCPStatefulToolsWireContract drives real file, history, memory, and user-request services through HTTP.
func TestMCPStatefulToolsWireContract(t *testing.T) {
	for _, proto := range []string{mcpgo.ProtocolVersion20251125, mcpgo.ProtocolVersion20260728} {
		t.Run(proto, func(t *testing.T) {
			f := newContractFixture(t)
			c := newContractClient(t, f.server, contractKey, proto)
			other := newContractClient(t, f.server, contractOtherKey, proto)
			t.Run("files_and_versions", func(t *testing.T) {
				const project, path, renamed = "contract", "/docs/a.txt", "/docs/b.txt"
				const original, changed = "contract hello <tag>", "replacement content"
				require.Equal(t, false, c.object(t, "file_stat", map[string]any{"project": project, "path": path})["exists"])
				first := c.object(t, "file_write", map[string]any{"project": project, "path": path, "content": original, "create_only": true})
				require.NotEmpty(t, first["version"])
				require.Equal(t, original, c.object(t, "file_read", map[string]any{"project": project, "path": path})["content"])
				require.Equal(t, false, other.object(t, "file_stat", map[string]any{"project": project, "path": path})["exists"])
				require.NotContains(t, other.call(t, "file_read", map[string]any{"project": project, "path": path}, true), original)
				list := c.object(t, "file_list", map[string]any{"project": project, "path": "/docs", "depth": 1, "limit": 10})
				require.NotEmpty(t, list["entries"])
				require.NoError(t, f.files.NewIndexWorker().RunOnce(t.Context()))
				search := c.object(t, "file_search", map[string]any{"project": project, "query": "contract hello", "path_prefix": "/docs"})
				require.NotEmpty(t, search["chunks"])
				next := c.object(t, "file_write", map[string]any{"project": project, "path": path, "content": changed, "mode": "TRUNCATE", "expected_version": first["version"]})
				require.NotEqual(t, first["version"], next["version"])
				history := c.call(t, "file_list_versions", map[string]any{"project": project, "path": path}, false)
				var snapshots struct {
					Versions []struct {
						ID string `json:"id"`
					}
				}
				require.NoError(t, json.Unmarshal([]byte(history), &snapshots))
				require.NotEmpty(t, snapshots.Versions, "%s", history)
				historyID := snapshots.Versions[0].ID
				require.NotEmpty(t, historyID)
				selector := map[string]any{"project": project, "path": path, "history_id": historyID}
				require.Equal(t, original, c.object(t, "file_read_version", selector)["content"])
				selector["expected_version"] = first["version"]
				require.Contains(t, c.call(t, "file_restore_version", selector, true), "VERSION")
				require.Equal(t, changed, c.object(t, "file_read", map[string]any{"project": project, "path": path})["content"])
				selector["expected_version"] = next["version"]
				restored := c.object(t, "file_restore_version", selector)
				require.Equal(t, original, c.object(t, "file_read", map[string]any{"project": project, "path": path})["content"])
				require.EqualValues(t, 1, c.object(t, "file_rename", map[string]any{"project": project, "from_path": path, "to_path": renamed, "expected_version": restored["version"]})["moved_count"])
				live := c.object(t, "file_read", map[string]any{"project": project, "path": renamed})
				require.Equal(t, original, live["content"])
				require.EqualValues(t, 1, c.object(t, "file_delete", map[string]any{"project": project, "path": renamed, "expected_version": live["version"]})["deleted_count"])
				require.Equal(t, false, c.object(t, "file_stat", map[string]any{"project": project, "path": renamed})["exists"])
			})
			t.Run("memory_turn_and_retry", func(t *testing.T) {
				const prompt = "Remember the synthetic blue notebook."
				msg := []map[string]any{{"type": "message", "role": "user", "content": []map[string]string{{"type": "input_text", "text": prompt}}}}
				ids := map[string]any{"project": "memory-contract", "session_id": "session", "user_id": "fixture"}
				input := map[string]any{"project": ids["project"], "session_id": ids["session_id"], "user_id": ids["user_id"], "turn_id": "first", "current_input": msg, "max_input_tok": 12000}
				first := c.call(t, "memory_before_turn", input, false)
				require.Contains(t, first, prompt)
				after := map[string]any{"project": ids["project"], "session_id": ids["session_id"], "user_id": ids["user_id"], "turn_id": "first", "input_items": msg}
				require.Equal(t, true, c.object(t, "memory_after_turn", after)["ok"])
				require.Equal(t, true, c.object(t, "memory_after_turn", after)["ok"], "retry must acknowledge the same turn")
				list := c.object(t, "memory_list_dir_with_abstract", map[string]any{"project": ids["project"], "session_id": ids["session_id"], "path": "", "depth": 8, "limit": 30})
				require.Contains(t, list, "summaries")
				require.Equal(t, true, c.object(t, "memory_run_maintenance", map[string]any{"project": ids["project"], "session_id": ids["session_id"]})["ok"])
				require.Contains(t, c.call(t, "memory_after_turn", map[string]any{"project": 12}, true), "INVALID_ARGUMENT")
			})
			t.Run("user_directives", func(t *testing.T) {
				owner := mustAuthorizationContext(t, contractKey)
				task := map[string]any{"task_id": "contract-task"}
				_, err := f.prefs.CreateRequest(t.Context(), owner, "Synthetic queued directive.", "contract-task")
				require.NoError(t, err)
				require.Equal(t, "empty", other.object(t, "get_user_request", task)["status"])
				require.Contains(t, c.call(t, "get_user_request", task, false), "Synthetic queued directive.")
				require.Equal(t, "empty", c.object(t, "get_user_request", task)["status"])
				answerDone := make(chan error, 1)
				go func() {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					ticker := time.NewTicker(20 * time.Millisecond)
					defer ticker.Stop()
					for {
						pending, _, err := f.ask.ListRequests(ctx, owner)
						if err != nil {
							answerDone <- err
							return
						}
						for _, request := range pending {
							if request.Question == "Fixture question?" {
								_, err = f.ask.AnswerRequest(ctx, owner, request.ID, "Fixture answer.")
								answerDone <- err
								return
							}
						}
						select {
						case <-ctx.Done():
							answerDone <- ctx.Err()
							return
						case <-ticker.C:
						}
					}
				}()
				require.Equal(t, "Fixture answer.", c.object(t, "ask_user", map[string]any{"question": "Fixture question?"})["answer"])
				require.NoError(t, <-answerDone)
			})
		})
	}
}

// TestMCPPaidToolsWireContract runs paid adapters with synthetic providers and billing.
func TestMCPPaidToolsWireContract(t *testing.T) {
	logger, err := glog.NewWithName("mcp-paid-contract", glog.LevelError)
	require.NoError(t, err)
	settings := rag.LoadSettingsFromConfig()
	settings.EmbeddingModel = "fixture-model"
	// Only the regex search path is exercised: no embeddings are requested.
	embeddingFixture := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(embeddingFixture.Close)
	settings.OpenAIBaseURL = embeddingFixture.URL
	var service *rag.Service
	if dsn := os.Getenv("FILEIO_TEST_POSTGRES_DSN"); dsn != "" {
		cfg, err := pgx.ParseConfig(dsn)
		require.NoError(t, err)
		admin := stdlib.OpenDB(*cfg)
		t.Cleanup(func() { require.NoError(t, admin.Close()) })
		schema := "mcp_contract_" + strings.ToLower(rand.Text())
		_, err = admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, cleanupErr := admin.Exec("DROP SCHEMA " + schema + " CASCADE")
			require.NoError(t, cleanupErr)
		})
		cfg.RuntimeParams["search_path"] = schema + ",public"
		db := stdlib.OpenDB(*cfg)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		service, err = rag.NewService(db, contractEmbedding(1536), nil, settings, logger)
		require.NoError(t, err)
	}
	search := &stubSearchProvider{output: &searchlib.SearchOutput{Items: []searchlib.SearchResultItem{
		{URL: "https://example.com/result", Name: "Synthetic search result", Snippet: "Fixture snippet"},
	}}}
	reporter := &behaviorBillingReporter{}
	audit := &behaviorRecorder{}
	s, err := NewServer(search, nil, nil, service, settings, nil, nil, nil, audit, ToolsSettings{
		WebSearchEnabled: true, ExtractKeyInfoEnabled: true, FindToolEnabled: true,
	}, logger, WithAuthenticator(authtest.NewAcceptAll()), func(shared *sharedServerServices) {
		shared.consume = func(ctx context.Context, key string, price oneapi.Price, reason string) (oneapi.ConsumeReceipt, error) {
			return oneapi.ConsumeReceipt{}, reporter.Check(ctx, key, price, reason)
		}
	})
	require.NoError(t, err)
	endpoint := httptest.NewServer(s.Handler())
	t.Cleanup(endpoint.Close)
	for _, proto := range []string{mcpgo.ProtocolVersion20251125, mcpgo.ProtocolVersion20260728} {
		t.Run(proto, func(t *testing.T) {
			c := newContractClient(t, endpoint, contractKey, proto)
			list, _ := c.list(t, nil)
			names := []string{"find_tool", "web_search"}
			if service != nil {
				names = append([]string{"extract_key_info"}, names...)
			}
			require.Equal(t, names, contractToolNames(list))
			for _, tc := range []struct {
				name  string
				args  map[string]any
				want  string
				price oneapi.Price
			}{
				{"web_search", map[string]any{"query": "fixture query"}, "Synthetic search result", oneapi.PriceWebSearch},
				{"extract_key_info", map[string]any{"query": "blue notebook", "materials": "A synthetic blue notebook is on the shelf.", "top_k": 1}, "blue notebook", oneapi.PriceExtractKeyInfo},
				{"find_tool", map[string]any{"query": "web_search", "mode": "regex", "return_references_only": true}, "web_search", oneapi.PriceFindTool},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if tc.name == "extract_key_info" && service == nil {
						t.Skip("set FILEIO_TEST_POSTGRES_DSN for real pgvector-backed RAG")
					}
					before := reporter.count()
					require.Contains(t, c.call(t, tc.name, tc.args, false), tc.want)
					require.Eventually(t, func() bool { return reporter.count() == before+1 }, time.Second, time.Millisecond)
					recorded := reporter.last()
					require.Equal(t, strings.TrimPrefix(contractKey, "Bearer "), recorded.apiKey)
					require.Equal(t, tc.price, recorded.price)
					require.Equal(t, tc.name, recorded.reason)
					require.Equal(t, tc.name, audit.last().ToolName)
					require.Equal(t, tc.price.Int(), audit.last().Cost)
				})
			}
		})
	}
}

// TestMCPFilteredDiscoveryPreservesRequestID verifies that preferences do not change RPC correlation.
func TestMCPFilteredDiscoveryPreservesRequestID(t *testing.T) {
	const requestID = "9007199254740993"
	f := newContractFixture(t)
	_, err := f.prefs.SetDisabledTools(t.Context(), mustAuthorizationContext(t, contractKey), []string{"file_read"})
	require.NoError(t, err)
	setID := func(req *http.Request) {
		raw, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.NoError(t, req.Body.Close())
		body := bytes.Replace(raw, []byte(`"contract-request"`), []byte(requestID), 1)
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
	}
	for _, key := range []string{contractOtherKey, contractKey} {
		c := newContractClient(t, f.server, key, mcpgo.ProtocolVersion20260728)
		res := c.request(t, mcpgo.MethodToolsList, nil, setID)
		require.Equal(t, http.StatusOK, res.status)
		require.Empty(t, res.fault)
		require.Equal(t, requestID, string(res.id), "preferences must not change the correlation ID")
	}
}
