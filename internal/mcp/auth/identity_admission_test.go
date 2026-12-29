package auth

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The new zero-cost proof shares admission, but cannot refresh or create an
// MCP verdict (which retains the existing quota-dependent validation).
func TestIdentityAdmissionPreservesMCPVerdict(t *testing.T) {
	auth, clock, authority := observedKeyAt(t)
	ctx := context.Background()
	clock.Advance(4 * time.Minute)
	release, err := auth.AdmitIdentityCall(ctx, observedBaseURL)
	require.NoError(t, err)
	release()
	_, err = auth.AdmitIdentityCall(ctx, "https://other.example")
	require.Error(t, err)
	clock.Advance(2 * time.Minute)
	_, err = auth.Authenticate(ctx, "Bearer sk-active")
	require.NoError(t, err)
	require.Equal(t, int64(2), authority.calls.Load(), "a zero-cost identity assertion must not extend MCP acceptance")
}
