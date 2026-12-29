package auth

import (
	"context"

	"github.com/Laisky/laisky-blog-graphql/library/billing/oneapi"
)

// AdmitIdentityCall shares the exact configured authority's per-source,
// global, concurrency and OneAPI egress budgets for a zero-cost SSO identity
// proof. It never reads or mutates MCP verdicts, which are quota-sensitive.
// In particular an exhausted-but-live SSO key cannot refresh MCP acceptance.
func (a *Authenticator) AdmitIdentityCall(ctx context.Context, baseURL string) (func(), error) {
	if a == nil || a.gate == nil || !a.ObservesAuthority(baseURL) {
		return nil, throttled(nil, "identity authority is not the configured authority")
	}
	return a.gate.admitRoute(ctx, callNewKey, oneapi.RouteTokenIdentity)
}
