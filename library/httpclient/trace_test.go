package httpclient

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
)

func TestInjectTraceContext(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/synthetic", nil)
	req.Header.Set("traceparent", "forged")
	req.Header.Set("tracestate", "private=synthetic")
	req.Header.Set("baggage", "private=synthetic")
	req.Header.Set("Accept", "application/json")
	InjectTraceContext(req)
	require.Empty(t, req.Header.Get("traceparent"))
	require.Empty(t, req.Header.Get("tracestate"))
	require.Empty(t, req.Header.Get("baggage"))
	require.Equal(t, "application/json", req.Header.Get("Accept"))
	tid, err := trace.TraceIDFromHex("11111111111111111111111111111111")
	require.NoError(t, err)
	sid, err := trace.SpanIDFromHex("2222222222222222")
	require.NoError(t, err)
	state, err := trace.ParseTraceState("private=synthetic")
	require.NoError(t, err)
	req = req.WithContext(trace.ContextWithSpanContext(req.Context(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled, TraceState: state,
	})))
	req.Header = nil
	InjectTraceContext(req)
	require.Equal(t, "00-11111111111111111111111111111111-2222222222222222-01", req.Header.Get("traceparent"))
	require.Empty(t, req.Header.Get("tracestate"))
	require.Empty(t, req.Header.Get("baggage"))
	InjectTraceContext(nil)
}
