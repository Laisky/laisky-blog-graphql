package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFreshKeyValidationPreservesMCPVerdict(t *testing.T) {
	var calls atomic.Int64
	var status atomic.Int32
	status.Store(http.StatusOK)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		require.Equal(t, OneAPITokenBalancePath, req.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(status.Load()))
		if status.Load() == http.StatusOK {
			_, _ = w.Write([]byte(`{"success":true,"data":{"remain_quota":1,"used_quota":0,"unlimited_quota":false}}`))
		}
	}))
	defer server.Close()
	validator, err := NewOneAPITokenValidator(server.URL, server.Client())
	require.NoError(t, err)
	clock := &fakeClock{now: time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)}
	auth, err := NewAuthenticator(validator, AuthenticatorOptions{Now: clock.Now})
	require.NoError(t, err)
	ctx := context.Background()
	_, err = auth.Authenticate(ctx, "Bearer sk-active")
	require.NoError(t, err)
	clock.Advance(4 * time.Minute)
	require.NoError(t, auth.VerifyFreshKey(ctx, "sk-active"))
	require.Equal(t, int64(2), calls.Load())
	status.Store(http.StatusUnauthorized)
	require.ErrorIs(t, auth.VerifyFreshKey(ctx, "sk-active"), ErrCredentialRejected)
	status.Store(http.StatusServiceUnavailable)
	require.ErrorIs(t, auth.VerifyFreshKey(ctx, "sk-active"), ErrValidationUnavailable)
	status.Store(http.StatusOK)
	clock.Advance(2 * time.Minute)
	_, err = auth.Authenticate(ctx, "Bearer sk-active")
	require.NoError(t, err)
	require.Equal(t, int64(5), calls.Load(), "SSO verification must not refresh MCP verdicts")
}
