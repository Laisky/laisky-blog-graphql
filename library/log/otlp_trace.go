package log

import (
	"context"
	"crypto/tls"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// RequestTracer returns the private request tracer only for explicitly enabled telemetry.
// Existing consumers and process-global providers remain unchanged.
func RequestTracer() trace.Tracer {
	r := activeOTLP.Load()
	if r == nil || r.traceProvider == nil {
		return nil
	}
	return r.traceProvider.Tracer("github.com/Laisky/laisky-blog-graphql/internal/web")
}

// newPrivateTraceProvider reuses the already-validated authenticated HTTP transport.
// Public callers cannot force sampling through their traceparent sampled bit.
func newPrivateTraceProvider(ctx context.Context, endpoint, bearer string, client *http.Client, tlsConfig *tls.Config, config otlpConfig, identity *resource.Resource) (*sdktrace.TracerProvider, error) {
	exporter, err := otlptracehttp.New(ctx,
		otlptracehttp.WithEndpointURL(endpoint),
		otlptracehttp.WithHeaders(map[string]string{"Authorization": "Bearer " + bearer}),
		otlptracehttp.WithTLSClientConfig(tlsConfig),
		otlptracehttp.WithHTTPClient(client),
		otlptracehttp.WithCompression(otlptracehttp.NoCompression),
		otlptracehttp.WithTimeout(config.timeout),
		otlptracehttp.WithRetry(otlptracehttp.RetryConfig{Enabled: true, InitialInterval: 100 * time.Millisecond, MaxInterval: time.Second, MaxElapsedTime: config.timeout}),
	)
	if err != nil {
		return nil, errors.New("cannot initialize application OTLP trace exporter")
	}
	processor := sdktrace.NewBatchSpanProcessor(privateTraceExporter{exporter},
		sdktrace.WithMaxQueueSize(config.queueSize), sdktrace.WithMaxExportBatchSize(config.batchSize),
		sdktrace.WithBatchTimeout(config.interval), sdktrace.WithExportTimeout(config.timeout))
	return sdktrace.NewTracerProvider(
		sdktrace.WithResource(identity),
		sdktrace.WithSampler(requestSampler{local: sdktrace.TraceIDRatioBased(0.05), remote: func() bool { return rand.Float64() < 0.05 }}),
		sdktrace.WithRawSpanLimits(sdktrace.SpanLimits{AttributeCountLimit: 8, AttributeValueLengthLimit: 256, EventCountLimit: 0, LinkCountLimit: 0}),
		sdktrace.WithSpanProcessor(processor),
	), nil
}

// requestSampler keeps the OTel ratio sampler for locally generated trace IDs.
// Remote clients choose both their trace ID and sampled flag. An independent
// local decision prevents either from selecting our trace export budget.
type requestSampler struct {
	local  sdktrace.Sampler
	remote func() bool
}

func (s requestSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	if !trace.SpanContextFromContext(p.ParentContext).IsRemote() {
		return s.local.ShouldSample(p)
	}
	if s.remote() {
		return sdktrace.SamplingResult{Decision: sdktrace.RecordAndSample}
	}
	return sdktrace.SamplingResult{Decision: sdktrace.Drop}
}

func (s requestSampler) Description() string { return "local ratio; independent remote admission" }

// privateTraceExporter keeps transport diagnostics free of endpoints and bearer values.
type privateTraceExporter struct{ delegate sdktrace.SpanExporter }

func (e privateTraceExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if err := e.delegate.ExportSpans(ctx, spans); err != nil {
		return errors.New("application OTLP trace export failed")
	}
	return nil
}

func (e privateTraceExporter) Shutdown(ctx context.Context) error {
	if err := e.delegate.Shutdown(ctx); err != nil {
		return errors.New("application OTLP trace exporter shutdown failed")
	}
	return nil
}

// WithRequestTrace binds generated request-span identity to the existing immutable logger branch.
// Stdout receives the same identity as OTLP logs; tracing disabled leaves the logger unchanged.
func WithRequestTrace(logger glog.Logger, ctx context.Context) glog.Logger {
	if r := activeOTLP.Load(); r == nil || r.traceProvider == nil {
		return logger
	}
	span := trace.SpanContextFromContext(ctx)
	if !span.IsValid() {
		return logger
	}
	return logger.With(
		zap.String("trace_id", span.TraceID().String()),
		zap.String("span_id", span.SpanID().String()),
		zap.String("trace_flags", span.TraceFlags().String()),
	)
}

// traceLogContext reconstructs trace correlation only from unambiguous valid root attributes.
// Duplicate trace fields are never used for correlation; other structured log fields are retained.
func traceLogContext(attrs []attribute.KeyValue) context.Context {
	values := map[string]string{}
	for _, field := range attrs {
		key := string(field.Key)
		if key != "trace_id" && key != "span_id" && key != "trace_flags" {
			continue
		}
		value := field.Value
		if value.Type() == attribute.SLICE {
			members := value.AsSlice()
			if len(members) != 1 {
				return context.Background()
			}
			value = members[0]
		}
		if value.Type() != attribute.STRING {
			return context.Background()
		}
		values[key] = value.AsString()
	}
	tid, terr := trace.TraceIDFromHex(values["trace_id"])
	sid, serr := trace.SpanIDFromHex(values["span_id"])
	if terr != nil || serr != nil {
		return context.Background()
	}
	var flags trace.TraceFlags
	switch values["trace_flags"] {
	case "00":
	case "01":
		flags = trace.FlagsSampled
	default:
		return context.Background()
	}
	return trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: flags}))
}
