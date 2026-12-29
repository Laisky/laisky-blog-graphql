package web

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
)

func TestSSOAPIKeyAuthorityHTTPContract(t *testing.T) {
	owner, key := uuid.NewString(), uuid.NewString()
	const apiKey = "local-authority-fixture"
	var mode atomic.Int32
	var reached atomic.Int32
	forbidden := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached.Add(1); w.WriteHeader(http.StatusOK) }))
	defer forbidden.Close()
	authority := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, oneAPIIdentityPath, r.URL.Path)
		require.Empty(t, r.URL.RawQuery)
		require.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch mode.Load() {
		case 1:
			w.WriteHeader(http.StatusUnauthorized)
		case 2:
			http.Redirect(w, r, forbidden.URL, http.StatusFound)
		case 3:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 4:
			_, _ = w.Write([]byte(`{"success":true,"data":{"user_uuid":"bad","token_uuid":"bad"}}`))
		case 5:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>"))
		default:
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"user_uuid":"` + owner + `","token_uuid":"` + key + `"}}`))
		}
	}))
	defer authority.Close()
	gotOwner, gotKey, err := fetchKeyIdentity(t.Context(), authority.URL, apiKey, authority.Client())
	require.NoError(t, err)
	require.Equal(t, owner, gotOwner)
	require.Equal(t, key, gotKey)
	mode.Store(1)
	_, _, err = fetchKeyIdentity(t.Context(), authority.URL, apiKey, authority.Client())
	require.ErrorIs(t, err, blogoneapi.ErrKeyIdentityDenied)
	for _, value := range []int32{2, 3, 4, 5} {
		mode.Store(value)
		_, _, err = fetchKeyIdentity(t.Context(), authority.URL, apiKey, authority.Client())
		require.ErrorIs(t, err, blogoneapi.ErrKeyIdentityUnavailable)
	}
	require.Zero(t, reached.Load(), "credential may not follow redirects")
}
