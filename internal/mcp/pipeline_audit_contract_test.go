package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	glog "github.com/Laisky/go-utils/v6/log"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/auth/authtest"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/calllog"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/rag"
	"github.com/Laisky/laisky-blog-graphql/library/billing/oneapi"
	searchlib "github.com/Laisky/laisky-blog-graphql/library/search"
)

// TestMCPPipelineAuditWireContract exercises the pipeline invoker installed by
// NewServer. Only the paid step may consume quota, even when it fails.
func TestMCPPipelineAuditWireContract(t *testing.T) {
	for _, proto := range []string{mcpgo.ProtocolVersion20251125, mcpgo.ProtocolVersion20260728} {
		for _, outcome := range []oneapi.BillingOutcome{oneapi.BillingAccepted, oneapi.BillingDenied} {
			t.Run(proto+"/"+string(outcome), func(t *testing.T) {
				testPipelineAudit(t, proto, outcome)
			})
		}
	}
}

func testPipelineAudit(t *testing.T, protocol string, outcome oneapi.BillingOutcome) {
	t.Helper()
	logger, err := glog.NewWithName("mcp-pipe-contract", glog.LevelError)
	require.NoError(t, err)
	reporter := &behaviorBillingReporter{}
	audit := &behaviorRecorder{}
	search := &stubSearchProvider{output: &searchlib.SearchOutput{}}
	s, err := NewServer(search, nil, nil, nil, rag.Settings{}, &behaviorFileService{}, nil, nil, audit, ToolsSettings{
		WebSearchEnabled: true, FileIOEnabled: true, MCPPipeEnabled: true,
	}, logger, WithAuthenticator(authtest.NewAcceptAll()), func(shared *sharedServerServices) {
		shared.consume = func(ctx context.Context, key string, price oneapi.Price, reason string) (oneapi.ConsumeReceipt, error) {
			if err := reporter.Check(ctx, key, price, reason); err != nil {
				return oneapi.ConsumeReceipt{}, err
			}
			if reason == "web_search" && outcome == oneapi.BillingDenied {
				return oneapi.ConsumeReceipt{}, &oneapi.BillingError{Outcome: oneapi.BillingDenied, Status: http.StatusForbidden}
			}
			return oneapi.ConsumeReceipt{}, nil
		}
	})
	require.NoError(t, err)
	endpoint := httptest.NewServer(s.Handler())
	t.Cleanup(endpoint.Close)
	client := newContractClient(t, endpoint, contractKey, protocol)
	client.call(t, "mcp_pipe", map[string]any{
		"steps": []map[string]any{
			{"id": "stat", "tool": "file_stat", "args": map[string]any{"project": "test", "path": "/file"}},
			{"id": "search", "tool": "web_search", "args": map[string]any{"query": "fixture query"}},
		},
	}, outcome == oneapi.BillingDenied)

	key := strings.TrimPrefix(contractKey, "Bearer ")
	status, cost := calllog.StatusSuccess, oneapi.PriceWebSearch.Int()
	if outcome == oneapi.BillingDenied {
		status, cost = calllog.StatusError, 0
	}
	audit.mu.Lock()
	rows := slices.Clone(audit.records)
	audit.mu.Unlock()
	require.Equal(t, 3, len(rows), "each step and the pipeline must be audited exactly once")
	free := &calllog.BillingMetadata{Outcome: string(oneapi.BillingNotAttempted)}
	paid := &calllog.BillingMetadata{Outcome: string(outcome), Price: oneapi.PriceWebSearch.Int(), Charged: outcome == oneapi.BillingAccepted}
	for i, want := range []calllog.RecordInput{
		{ToolName: "file_stat", Status: calllog.StatusSuccess, Billing: free},
		{ToolName: "web_search", Status: status, Billing: paid, Cost: cost},
		{ToolName: "mcp_pipe", Status: status, Billing: free},
	} {
		require.Equal(t, want.ToolName, rows[i].ToolName)
		require.Equal(t, key, rows[i].APIKey)
		require.Equal(t, want.Status, rows[i].Status)
		require.Equal(t, want.Cost, rows[i].Cost)
		require.Equal(t, want.Billing, rows[i].Billing)
	}

	// Free calls report asynchronously, so their relative order is unspecified.
	require.Eventually(t, func() bool { return reporter.count() >= 3 }, time.Second, time.Millisecond)
	reporter.mu.Lock()
	calls := slices.Clone(reporter.calls)
	reporter.mu.Unlock()
	require.ElementsMatch(t, []behaviorBillingCall{
		{apiKey: key, reason: "file_stat"},
		{apiKey: key, reason: "web_search", price: oneapi.PriceWebSearch},
		{apiKey: key, reason: "mcp_pipe"},
	}, calls)
}
