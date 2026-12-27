package log

import (
	"bytes"
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	logSDK "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	tracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestTraceLogContext(t *testing.T) {
	valid := []attribute.KeyValue{
		attribute.String("trace_id", "11111111111111111111111111111111"),
		attribute.String("span_id", "2222222222222222"),
		attribute.String("trace_flags", "01"),
	}
	ctx := traceLogContext(valid)
	span := trace.SpanContextFromContext(ctx)
	require.True(t, span.IsValid())
	require.Equal(t, "11111111111111111111111111111111", span.TraceID().String())
	require.Equal(t, "2222222222222222", span.SpanID().String())
	require.True(t, span.IsSampled())
	require.False(t, trace.SpanContextFromContext(traceLogContext(nil)).IsValid())
	require.False(t, trace.SpanContextFromContext(traceLogContext(valid[:2])).IsValid())
	duplicate := groupOTLPMultimap(append(append([]attribute.KeyValue(nil), valid...), attribute.String("trace_id", "33333333333333333333333333333333")))
	require.False(t, trace.SpanContextFromContext(traceLogContext(duplicate)).IsValid())
	unrelated := groupOTLPMultimap(append(append([]attribute.KeyValue(nil), valid...), attribute.String("other", "a"), attribute.String("other", "b")))
	require.Equal(t, span, trace.SpanContextFromContext(traceLogContext(unrelated)))
}

func TestPrivateTraceExporterAndLogCorrelation(t *testing.T) {
	t.Run("TLS", func(t *testing.T) { checkTraceCollector(t, false) })
	t.Run("guarded_private_HTTP", func(t *testing.T) { checkTraceCollector(t, true) })
}

func checkTraceCollector(t *testing.T, private bool) {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:1/forbidden")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "X-Private=synthetic-forbidden-env")
	logs := &otlpCapture{}
	spans := make(chan *tracepb.ExportTraceServiceRequest, 4)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/logs" {
			logs.ServeHTTP(w, r)
			return
		}
		if r.URL.Path != "/v1/traces" || r.Header.Get("Authorization") != "Bearer "+syntheticOTLPToken || r.Header.Get("X-Private") != "" {
			http.Error(w, "invalid synthetic request", http.StatusUnauthorized)
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		request := new(tracepb.ExportTraceServiceRequest)
		if err != nil || proto.Unmarshal(data, request) != nil {
			http.Error(w, "invalid synthetic fixture", http.StatusBadRequest)
			return
		}
		spans <- request
		w.Header().Set("Content-Type", "application/x-protobuf")
	})
	var srv *httptest.Server
	if private {
		srv = httptest.NewServer(handler)
	} else {
		srv = httptest.NewTLSServer(handler)
	}
	t.Cleanup(srv.Close)
	tokenFile, caFile := filepath.Join(t.TempDir(), "token"), filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(tokenFile, []byte(syntheticOTLPToken), 0600))
	cfg := otlpConfig{endpoint: srv.URL + "/v1/logs", tokenFile: tokenFile, caFile: caFile,
		host: "test-b1", environment: "test", queueSize: 8, batchSize: 2, interval: 10 * time.Millisecond, timeout: time.Second}
	var lookups, dials atomic.Int64
	if private {
		cfg.endpoint = "http://observability-edge:4319"
		cfg.allowPrivateHTTP = true
		cfg.privateLookupIP = func(_ context.Context, network, host string) ([]netip.Addr, error) {
			if network != "ip" || host != "observability-edge" {
				return nil, fmt.Errorf("unexpected lookup")
			}
			lookups.Add(1)
			return []netip.Addr{netip.MustParseAddr("172.19.0.10")}, nil
		}
		cfg.privateDial = func(ctx context.Context, network, address string) (net.Conn, error) {
			if network != "tcp4" || address != "172.19.0.10:4319" {
				return nil, fmt.Errorf("unexpected dial")
			}
			dials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, "tcp4", srv.Listener.Addr().String())
		}
	} else {
		require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600))
	}
	disabled, err := newOTLPRuntime(t.Context(), cfg)
	require.NoError(t, err)
	require.Nil(t, disabled.traceProvider)
	stopOTLP(t, disabled)
	cfg.traceEnabled = true
	r, err := newOTLPRuntime(t.Context(), cfg)
	require.NoError(t, err)
	tracer := r.traceProvider.Tracer("synthetic")
	// The deterministic low locally generated trace ID is sampled.
	tid, err := trace.TraceIDFromHex("00000000000000000000000000000001")
	require.NoError(t, err)
	sid, err := trace.SpanIDFromHex("2222222222222222")
	require.NoError(t, err)
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid}))
	spanCtx, span := tracer.Start(ctx, "GET /synthetic")
	sc := span.SpanContext()
	require.True(t, sc.IsSampled())
	span.End()
	// Parent sampled=1 cannot force selection of a high local trace ID.
	high, err := trace.TraceIDFromHex("ffffffffffffffffffffffffffffffff")
	require.NoError(t, err)
	ctx = trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: high, SpanID: sid, TraceFlags: trace.FlagsSampled}))
	_, rejected := tracer.Start(ctx, "not-sampled")
	require.False(t, rejected.SpanContext().IsSampled())
	rejected.End()
	oldActive := activeOTLP.Swap(r)
	t.Cleanup(func() { activeOTLP.Store(oldActive) })
	var stdout bytes.Buffer
	base, err := logSDK.NewWithName("graphql", logSDK.LevelInfo, zap.WrapCore(func(zapcore.Core) zapcore.Core {
		return zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(&stdout), zapcore.InfoLevel)
	}), privateOTLPOption())
	require.NoError(t, err)
	WithRequestTrace(base, spanCtx).Named("handler").With(zap.String("test", "synthetic")).Info("synthetic")
	stopOTLP(t, r)
	require.Contains(t, stdout.String(), sc.TraceID().String())
	require.Contains(t, stdout.String(), sc.SpanID().String())
	if private {
		require.Positive(t, lookups.Load())
		require.Equal(t, lookups.Load(), dials.Load())
	}
	select {
	case captured := <-spans:
		require.Len(t, captured.ResourceSpans, 1)
		require.Len(t, captured.ResourceSpans[0].ScopeSpans, 1)
		s := captured.ResourceSpans[0].ScopeSpans[0].Spans
		require.Len(t, s, 1)
		require.Equal(t, tid[:], s[0].TraceId)
		require.Equal(t, sid[:], s[0].ParentSpanId)
		require.Equal(t, "GET /synthetic", s[0].Name)
		logRecords := logs.records()
		require.Len(t, logRecords, 1)
		require.Equal(t, s[0].TraceId, logRecords[0].TraceId)
		require.Equal(t, s[0].SpanId, logRecords[0].SpanId)
	default:
		t.Fatal("no authenticated OTLP trace payload captured")
	}
}

func TestIndependentRemoteTraceSampling(t *testing.T) {
	sampler := requestSampler{local: sdktrace.TraceIDRatioBased(0.05), remote: func() bool { return false }}
	low, err := trace.TraceIDFromHex("00000000000000000000000000000001")
	require.NoError(t, err)
	high, err := trace.TraceIDFromHex("ffffffffffffffffffffffffffffffff")
	require.NoError(t, err)
	sid, err := trace.SpanIDFromHex("2222222222222222")
	require.NoError(t, err)
	for _, tid := range []trace.TraceID{low, high} {
		for _, flags := range []trace.TraceFlags{0, trace.FlagsSampled} {
			ctx := trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: flags}))
			p := sdktrace.SamplingParameters{ParentContext: ctx, TraceID: tid}
			require.Equal(t, sdktrace.Drop, sampler.ShouldSample(p).Decision)
			accepted := requestSampler{local: sampler.local, remote: func() bool { return true }}
			require.Equal(t, sdktrace.RecordAndSample, accepted.ShouldSample(p).Decision)
		}
	}
}

func TestTraceConfigurationOptIn(t *testing.T) {
	configureOTLPMu.Lock()
	old := configuredOTLP
	configuredOTLP = nil
	configureOTLPMu.Unlock()
	oldActive := activeOTLP.Swap(nil)
	t.Cleanup(func() {
		configureOTLPMu.Lock()
		configuredOTLP = old
		configureOTLPMu.Unlock()
		activeOTLP.Store(oldActive)
	})
	t.Setenv("APP_LOG_OTLP_ENDPOINT", "")
	t.Setenv("APP_TRACE_OTLP_ENABLED", "true")
	_, err := ConfigureOTLP(context.Background())
	require.ErrorContains(t, err, "require the configured log endpoint")
	t.Setenv("APP_TRACE_OTLP_ENABLED", "invalid")
	_, err = ConfigureOTLP(context.Background())
	require.ErrorContains(t, err, "invalid application OTLP trace opt-in")
	t.Setenv("APP_TRACE_OTLP_ENABLED", "false")
	shutdown, err := ConfigureOTLP(context.Background())
	require.NoError(t, err)
	require.Nil(t, RequestTracer())
	require.NoError(t, shutdown(context.Background()))
	config := otlpFixture(t, new(otlpCapture))
	for k, v := range map[string]string{
		"APP_LOG_OTLP_ENDPOINT": config.endpoint, "APP_LOG_OTLP_TOKEN_FILE": config.tokenFile,
		"APP_LOG_OTLP_CA_FILE": config.caFile, "APP_LOG_OTLP_HOST": config.host,
		"APP_LOG_OTLP_ENV": config.environment, "APP_TRACE_OTLP_ENABLED": "true",
	} {
		t.Setenv(k, v)
	}
	shutdown, err = ConfigureOTLP(context.Background())
	require.NoError(t, err)
	require.NotNil(t, RequestTracer())
	require.NoError(t, shutdown(context.Background()))
	require.Nil(t, RequestTracer())
}
