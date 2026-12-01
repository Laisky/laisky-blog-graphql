package files_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gmw "github.com/Laisky/gin-middlewares/v7"
	logsdk "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"

	"github.com/Laisky/laisky-blog-graphql/internal/library/fileio"
	"github.com/Laisky/laisky-blog-graphql/internal/library/models"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/ctxkeys"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	ragplugin "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugins/rag"
)

func TestFileIOPostgresCallerDeadlineAcrossEntrypoints(t *testing.T) {
	f := newEntrypointFixture(t, "postgres")
	core, observed := observer.New(zap.DebugLevel)
	logger, err := logsdk.NewWithName("fileio-admission-test", logsdk.LevelDebug, zap.WrapCore(func(zapcore.Core) zapcore.Core { return core }))
	require.NoError(t, err)
	f.ctx = gmw.SetLogger(f.ctx, logger)
	f.toolCtx = gmw.SetLogger(f.toolCtx, logger)
	gate := &commitGate{prepared: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(gate.Release)
	holder := f.service(t, 0, gate)
	done := make(chan error, 1)
	go func() {
		_, err := holder.Write(f.ctx, f.auth, "race", "/holder.txt", "holder", "utf-8", 0, files.WriteModeTruncate)
		done <- err
	}()
	select {
	case <-gate.prepared:
	case <-f.ctx.Done():
		t.Fatal("test did not acquire tenant lock")
	}

	t.Run("mcp", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(f.toolCtx, 200*time.Millisecond)
		defer cancel()
		result, err := f.writer.Handle(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{
			"project": "race", "path": "/mcp.txt", "content": "never", "mode": "TRUNCATE", "create_only": true,
		}}})
		require.NoError(t, err)
		wire, err := json.Marshal(result)
		require.NoError(t, err)
		require.True(t, result.IsError)
		require.Contains(t, string(wire), "REQUEST_TIMEOUT")
		require.NotContains(t, string(wire), "SEARCH_BACKEND_ERROR")
	})
	t.Run("http", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(f.ctx, 200*time.Millisecond)
		defer cancel()
		req := httptest.NewRequest(http.MethodPut, "/api/file", strings.NewReader(`{"project":"race","path":"/http.txt","content":"never"}`)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+f.auth.APIKey)
		req.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, req)
		require.Equal(t, http.StatusRequestTimeout, w.Code, w.Body.String())
	})
	t.Run("graphql", func(t *testing.T) {
		plugin, err := ragplugin.New(f.svc[1])
		require.NoError(t, err)
		resolver := &fileio.MutationResolver{Resolver: fileio.NewResolver(plugin, nil, nil, nil)}
		ctx, cancel := context.WithTimeout(f.toolCtx, 200*time.Millisecond)
		defer cancel()
		create := true
		result, err := resolver.FileWrite(ctx, "race", "/graphql.txt", "never", "utf-8", nil, models.FileIOWriteModeTruncate, nil, &create, nil)
		require.Nil(t, result)
		var gqlErr *gqlerror.Error
		require.ErrorAs(t, err, &gqlErr)
		require.Equal(t, "REQUEST_TIMEOUT", gqlErr.Extensions["code"])
		require.Equal(t, false, gqlErr.Extensions["retryable"])
		require.True(t, files.IsExpectedError(gqlErr.Err), "the production presenter must retain the typed origin")
	})
	t.Run("http disconnected caller", func(t *testing.T) {
		ctx, cancel := context.WithCancel(f.ctx)
		defer cancel()
		timer := time.AfterFunc(200*time.Millisecond, cancel)
		defer timer.Stop()
		req := httptest.NewRequest(http.MethodPut, "/api/file", strings.NewReader(`{"project":"race","path":"/cancel.txt","content":"never"}`)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+f.auth.APIKey)
		req.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, req)
		require.Empty(t, w.Body.String(), "a disconnected peer must not get an error body")
		require.Empty(t, w.Header().Get("Content-Type"))
		require.ErrorIs(t, ctx.Err(), context.Canceled)
	})
	t.Run("http tenant contention budget", func(t *testing.T) {
		w := f.request(http.MethodPut, "/api/file", `{"project":"race","path":"/busy.txt","content":"never"}`, "If-None-Match", "*")
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "resource busy")
	})
	require.Empty(t, observed.FilterLevelExact(zap.ErrorLevel).All(), "cancellation and contention must not generate ERROR logs")

	require.Zero(t, f.count(t, "mcp_files"))
	require.Zero(t, f.count(t, "mcp_file_versions"))
	require.Zero(t, f.count(t, "mcp_file_index_jobs"))
	gate.Release()
	require.NoError(t, <-done)
}

func TestFileIOPostgresPostAdmissionFailuresAreNotReplayable(t *testing.T) {
	f := newEntrypointFixture(t, "postgres")
	core, observed := observer.New(zap.DebugLevel)
	logger, err := logsdk.NewWithName("fileio-transaction-test", logsdk.LevelDebug, zap.WrapCore(func(zapcore.Core) zapcore.Core { return core }))
	require.NoError(t, err)
	ctx := context.WithValue(f.ctx, ctxkeys.Logger, logger)
	t.Run("real SQL write failure", func(t *testing.T) {
		// Test-local trigger fails an ordinary write after the real lock is held.
		_, err := f.db[1].ExecContext(ctx, `CREATE FUNCTION fileio_test_fail_write() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'synthetic-private-canary' USING ERRCODE = '58000'; END; $$;
CREATE TRIGGER fileio_test_fail_write BEFORE INSERT ON mcp_files FOR EACH ROW EXECUTE FUNCTION fileio_test_fail_write()`)
		require.NoError(t, err)
		_, err = f.svc[1].Write(ctx, f.auth, "race", "/bad.txt", "test", "utf-8", 0, files.WriteModeTruncate)
		wire, ok := files.AsError(err)
		require.True(t, ok)
		require.Equal(t, files.ErrCodeSearchBackend, wire.Code)
		require.False(t, wire.Retryable)
		require.NotContains(t, wire.Message, "synthetic-private-canary")
		entries := observed.FilterLevelExact(zap.ErrorLevel).All()
		require.Len(t, entries, 1)
		require.Equal(t, "execute mutation transaction", entries[0].ContextMap()["phase"])
		require.Equal(t, "58000", entries[0].ContextMap()["sqlstate"])
		require.NotContains(t, entries[0].ContextMap(), "error")
		_, err = f.db[1].ExecContext(ctx, "DROP TRIGGER fileio_test_fail_write ON mcp_files")
		require.NoError(t, err)
	})
	t.Run("caller cancels after mutation is staged", func(t *testing.T) {
		before := observed.FilterLevelExact(zap.ErrorLevel).Len()
		gate := &commitGate{prepared: make(chan struct{}), release: make(chan struct{})}
		defer gate.Release()
		service := f.service(t, 1, gate)
		child, stop := context.WithCancel(ctx)
		defer stop()
		done := make(chan error, 1)
		go func() {
			_, err := service.Write(child, f.auth, "race", "/cancel-after-admit.txt", "test", "utf-8", 0, files.WriteModeTruncate)
			done <- err
		}()
		select {
		case <-gate.prepared:
		case <-ctx.Done():
			t.Fatal("write never reached commit barrier")
		}
		stop()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
			wire, ok := files.AsError(err)
			require.True(t, ok)
			require.Equal(t, files.ErrCodeSearchBackend, wire.Code)
			require.False(t, wire.Retryable)
		case <-time.After(time.Second):
			t.Fatal("canceled write did not terminate")
		}
		entries := observed.FilterLevelExact(zap.ErrorLevel).All()
		require.Len(t, entries, before+1)
		require.Equal(t, "execute mutation transaction", entries[before].ContextMap()["phase"])
	})
	require.Zero(t, f.count(t, "mcp_files"))
	require.Zero(t, f.count(t, "mcp_file_versions"))
	require.Zero(t, f.count(t, "mcp_file_index_jobs"))
}
