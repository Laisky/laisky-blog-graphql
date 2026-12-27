package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/Laisky/laisky-blog-graphql/library/clientip"
)

func TestBoundedRequestTracing(t *testing.T) {
	setupGinTestMode()
	exp := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	policy, err := clientip.LoadPolicy(func(string) any { return nil })
	require.NoError(t, err)
	r, err := newServerEngineWithTracer(policy, urlPrefixConfig{}, provider.Tracer("test"))
	require.NoError(t, err)
	var handlerContext trace.SpanContext
	r.GET("/items/:id", func(c *gin.Context) {
		handlerContext = trace.SpanContextFromContext(c.Request.Context())
		c.Status(http.StatusOK)
	})
	r.GET("/failure", func(c *gin.Context) { c.Status(http.StatusBadGateway) })
	r.GET("/panic", func(c *gin.Context) { panic("synthetic-private-panic") })
	req := httptest.NewRequest(http.MethodGet, "/items/synthetic-private-id?secret=synthetic-private-query", nil)
	req.Header.Set("traceparent", "00-11111111111111111111111111111111-2222222222222222-01")
	req.Header.Set("tracestate", "vendor=synthetic-private-tracestate")
	req.Header.Set("baggage", "secret=synthetic-private-baggage")
	req.Header.Set("Authorization", "Bearer synthetic-private-auth")
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code)
	require.True(t, handlerContext.IsValid())
	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	s := spans[0]
	require.Equal(t, "GET /items/:id", s.Name)
	require.Equal(t, trace.SpanKindServer, s.SpanKind)
	require.Equal(t, "11111111111111111111111111111111", s.SpanContext.TraceID().String())
	require.Equal(t, "2222222222222222", s.Parent.SpanID().String())
	require.Equal(t, handlerContext, s.SpanContext)
	require.Empty(t, s.SpanContext.TraceState().String())
	require.ElementsMatch(t, []attribute.KeyValue{
		attribute.String("http.request.method", "GET"),
		attribute.String("http.route", "/items/:id"),
		attribute.Int("http.response.status_code", http.StatusOK),
	}, s.Attributes)
	req = httptest.NewRequest("SYNTHETICPRIVATE", "/synthetic-private-unmatched", nil)
	req.Header.Add("traceparent", "00-11111111111111111111111111111111-2222222222222222-01")
	req.Header.Add("traceparent", "00-33333333333333333333333333333333-4444444444444444-01")
	r.ServeHTTP(httptest.NewRecorder(), req)
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/failure", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/panic", nil))
	spans = exp.GetSpans()
	require.Len(t, spans, 4)
	require.Equal(t, "_OTHER unmatched", spans[1].Name)
	require.False(t, spans[1].Parent.IsValid())
	require.ElementsMatch(t, []attribute.KeyValue{attribute.String("http.request.method", "_OTHER"), attribute.Int("http.response.status_code", http.StatusNotFound)}, spans[1].Attributes)
	for _, failed := range spans[2:] {
		require.Equal(t, codes.Error, failed.Status.Code)
		require.Empty(t, failed.Status.Description)
		require.Empty(t, failed.Events)
	}
}

func TestDefaultEngineDoesNotEnableTracing(t *testing.T) {
	setupGinTestMode()
	policy, err := clientip.LoadPolicy(func(string) any { return nil })
	require.NoError(t, err)
	r, err := newServerEngineWithTracer(policy, urlPrefixConfig{}, nil)
	require.NoError(t, err)
	var observed trace.SpanContext
	r.GET("/default", func(c *gin.Context) {
		observed = trace.SpanContextFromContext(c.Request.Context())
		c.Status(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodGet, "/default", nil)
	req.Header.Set("traceparent", "00-11111111111111111111111111111111-2222222222222222-01")
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code)
	require.False(t, observed.IsValid())
}
