package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
)

func TestOneAPIAuthorityTracePropagation(t *testing.T) {
	headers := make(chan http.Header, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":{"remain_quota":10,"used_quota":0}}`))
	}))
	t.Cleanup(server.Close)
	tid, err := trace.TraceIDFromHex("11111111111111111111111111111111")
	require.NoError(t, err)
	sid, err := trace.SpanIDFromHex("2222222222222222")
	require.NoError(t, err)
	state, err := trace.ParseTraceState("private=synthetic-private-state")
	require.NoError(t, err)
	ctx := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled, TraceState: state}))
	validator, err := NewOneAPITokenValidator(server.URL, server.Client())
	require.NoError(t, err)
	_, err = validator.FetchBalance(ctx, "synthetic-api-key")
	require.NoError(t, err)
	withTrace := <-headers
	require.Equal(t, "00-11111111111111111111111111111111-2222222222222222-01", withTrace.Get("traceparent"))
	require.Empty(t, withTrace.Get("tracestate"))
	require.Empty(t, withTrace.Get("baggage"))
	_, err = validator.FetchBalance(t.Context(), "synthetic-api-key")
	require.NoError(t, err)
	withoutTrace := <-headers
	require.Empty(t, withoutTrace.Get("traceparent"))
}
