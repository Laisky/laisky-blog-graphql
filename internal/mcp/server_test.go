package mcp

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	logSDK "github.com/Laisky/go-utils/v6/log"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"

	glog "github.com/Laisky/go-utils/v6/log"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/askuser"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/auth/authtest"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/rag"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/userrequests"
)

func TestNewServerRequiresCapability(t *testing.T) {
	srv, err := NewServer(nil, nil, nil, nil, rag.Settings{}, nil, nil, nil, nil, ToolsSettings{}, glog.Shared)
	require.Nil(t, srv)
	require.Error(t, err)
}

func TestServerAvailableToolNames(t *testing.T) {
	srv := &Server{}
	require.Empty(t, srv.AvailableToolNames())
}

func TestResolveRequestAuthorizationHeader(t *testing.T) {
	t.Run("header first", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/mcp/?APIKEY=sk-query-token", nil)
		req.Header.Set("Authorization", "Bearer sk-header-token")

		authHeader, source := resolveRequestAuthorizationHeader(req)
		require.Equal(t, "Bearer sk-header-token", authHeader)
		require.Equal(t, "header", source)
	})

	t.Run("query fallback", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/mcp/?api_key=Bearer%20sk-query-token", nil)

		authHeader, source := resolveRequestAuthorizationHeader(req)
		require.Equal(t, "Bearer sk-query-token", authHeader)
		require.Equal(t, "query_apikey", source)
	})

	t.Run("none", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/mcp/", nil)

		authHeader, source := resolveRequestAuthorizationHeader(req)
		require.Equal(t, "", authHeader)
		require.Equal(t, "none", source)
	})
}

func TestWithAuthorizationHeaderNormalization(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/mcp/?APIKEY=sk-normalize-query", nil)
	recorder := httptest.NewRecorder()

	h := withAuthorizationHeaderNormalization(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer sk-normalize-query", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}), nil)

	h.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusNoContent, recorder.Code)
}

// newUserPreferenceServiceForToolsListTest builds a user preference service backed by sqlite for tools/list tests.
func newUserPreferenceServiceForToolsListTest(t *testing.T, dsn string) *userrequests.Service {
	t.Helper()

	db, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	service, err := userrequests.NewService(db, logSDK.Shared, nil, userrequests.Settings{})
	require.NoError(t, err)

	return service
}

// mustAuthorizationContext parses an Authorization header and returns a valid authorization context.
func mustAuthorizationContext(t *testing.T, authHeader string) *askuser.AuthorizationContext {
	t.Helper()

	return askuser.FromSharedContext(authtest.Verified(authHeader))
}
