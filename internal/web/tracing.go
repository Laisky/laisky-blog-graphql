package web

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// requestTracing records only canonical registered routes and bounded HTTP metadata.
// Do not import baggage, tracestate, URLs, parameters, headers, request bodies, or errors.
func requestTracing(tracer trace.Tracer) gin.HandlerFunc {
	return func(c *gin.Context) {
		request := c.Request
		ctx := request.Context()
		if values := request.Header.Values("Traceparent"); len(values) == 1 {
			ctx = (propagation.TraceContext{}).Extract(ctx, propagation.MapCarrier{"traceparent": values[0]})
		}
		method := boundedTraceMethod(request.Method)
		route := c.FullPath()
		name := method + " unmatched"
		attrs := []attribute.KeyValue{attribute.String("http.request.method", method)}
		if route != "" {
			name = method + " " + route
			attrs = append(attrs, attribute.String("http.route", route))
		}
		ctx, span := tracer.Start(ctx, name, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))
		c.Request = request.WithContext(ctx)
		defer func() {
			status := c.Writer.Status()
			span.SetAttributes(attribute.Int("http.response.status_code", status))
			if status >= 500 {
				span.SetStatus(codes.Error, "")
			}
			span.End()
		}()
		c.Next()
	}
}

func boundedTraceMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	default:
		return "_OTHER"
	}
}
