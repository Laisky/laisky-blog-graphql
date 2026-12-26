package httpclient

import (
	"context"
	"net/http"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// InjectTraceContext sends only W3C trace identity on a newly constructed,
// explicitly configured first-party upstream request. It must not be used on
// arbitrary URL fetching or applied to a redirect-following HTTP client.
func InjectTraceContext(request *http.Request) {
	if request == nil {
		return
	}
	// Only the active context, not a preexisting caller header, is authoritative.
	request.Header.Del("Traceparent")
	request.Header.Del("Tracestate")
	request.Header.Del("Baggage")
	span := trace.SpanContextFromContext(request.Context())
	if !span.IsValid() {
		return
	}
	if request.Header == nil {
		request.Header = make(http.Header)
	}
	// Do not expose vendor trace state or baggage to another service.
	clean := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: span.TraceID(), SpanID: span.SpanID(), TraceFlags: span.TraceFlags(),
	})
	(propagation.TraceContext{}).Inject(trace.ContextWithSpanContext(context.Background(), clean), propagation.HeaderCarrier(request.Header))
}
