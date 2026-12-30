package web

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	gconfig "github.com/Laisky/go-config/v2"
	"github.com/stretchr/testify/require"

	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
)

func TestSSOAPIKeyAuthorityHTTPContract(t *testing.T) {
	var mode atomic.Int32
	var reached atomic.Int32
	const apiKey = "local-authority-fixture"
	forbidden := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer forbidden.Close()
	authority := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, mcpauth.OneAPITokenBalancePath, r.URL.Path)
		require.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"))
		require.Empty(t, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		switch mode.Load() {
		case 1:
			w.WriteHeader(http.StatusUnauthorized)
		case 2:
			http.Redirect(w, r, forbidden.URL, http.StatusFound)
		case 3:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 4:
			_, _ = w.Write([]byte(`{"success":false}`))
		default:
			_, _ = w.Write([]byte(`{"success":true,"data":{"remain_quota":1,"used_quota":0,"unlimited_quota":false}}`))
		}
	}))
	defer authority.Close()
	validator, err := mcpauth.NewOneAPITokenValidator(authority.URL, authority.Client())
	require.NoError(t, err)
	auth, err := mcpauth.NewAuthenticator(validator, mcpauth.AuthenticatorOptions{})
	require.NoError(t, err)
	old := mcpauth.Installed()
	mcpauth.Install(auth)
	t.Cleanup(func() { mcpauth.Install(old) })
	oldEnabled := gconfig.Shared.Get("settings.mcp.auth.validation.enabled")
	gconfig.Shared.Set("settings.mcp.auth.validation.enabled", true)
	t.Cleanup(func() { gconfig.Shared.Set("settings.mcp.auth.validation.enabled", oldEnabled) })
	require.NoError(t, authenticateAPIKey(t.Context(), apiKey))
	mode.Store(1)
	require.ErrorIs(t, authenticateAPIKey(t.Context(), apiKey), blogoneapi.ErrKeyIdentityDenied)
	for _, v := range []int32{2, 3, 4} {
		mode.Store(v)
		require.ErrorIs(t, authenticateAPIKey(t.Context(), apiKey), blogoneapi.ErrKeyIdentityUnavailable)
	}
	require.Zero(t, reached.Load())
}
