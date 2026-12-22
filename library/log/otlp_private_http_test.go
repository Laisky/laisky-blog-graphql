package log

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"os"
	"testing"

	"github.com/Laisky/zap/zapcore"

	"github.com/stretchr/testify/require"
)

// TestOTLPPrivateHTTPConfigRequiresOptIn exercises the production environment entry point.
func TestOTLPPrivateHTTPConfigRequiresOptIn(t *testing.T) {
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
	token := t.TempDir() + "/token"
	require.NoError(t, os.WriteFile(token, []byte(syntheticOTLPToken), 0600))
	t.Setenv("APP_LOG_OTLP_ENDPOINT", "http://observability-edge:4319")
	t.Setenv("APP_LOG_OTLP_TOKEN_FILE", token)
	t.Setenv("APP_LOG_OTLP_CA_FILE", "/does-not-exist")
	t.Setenv("APP_LOG_OTLP_HOST", "b1")
	t.Setenv("APP_LOG_OTLP_ENV", "test")
	t.Setenv("APP_LOG_OTLP_ALLOW_PRIVATE_HTTP", "")
	_, err := ConfigureOTLP(context.Background())
	require.Error(t, err)
	t.Setenv("APP_LOG_OTLP_ALLOW_PRIVATE_HTTP", "true")
	shutdown, err := ConfigureOTLP(context.Background())
	require.NoError(t, err)
	require.NoError(t, shutdown(context.Background()))
}

// TestOTLPPrivateHTTPExport verifies the real SDK POST and bearer token through the
// guarded connection. Only the test socket mapping substitutes a local fixture.
func TestOTLPPrivateHTTPExport(t *testing.T) {
	capture := new(otlpCapture)
	server := httptest.NewServer(capture)
	t.Cleanup(server.Close)
	config := otlpFixture(t, new(otlpCapture))
	config.endpoint = "http://observability-edge:4319"
	config.caFile = "/does-not-exist"
	config.allowPrivateHTTP = true
	var lookups, dials atomic.Int64
	config.privateLookupIP = func(_ context.Context, network, host string) ([]netip.Addr, error) {
		if network != "ip" || host != "observability-edge" {
			return nil, fmt.Errorf("unexpected lookup")
		}
		lookups.Add(1)
		return []netip.Addr{netip.MustParseAddr("172.19.0.10")}, nil
	}
	config.privateDial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp4" || address != "172.19.0.10:4319" {
			return nil, fmt.Errorf("unexpected dial")
		}
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, "tcp4", server.Listener.Addr().String())
	}
	runtime, err := newOTLPRuntime(context.Background(), config)
	require.NoError(t, err)
	require.NoError(t, runtime.emit(zapcore.Entry{Level: zapcore.InfoLevel, Time: time.Now(), Message: "private test record"}, nil))
	stopOTLP(t, runtime)
	require.Equal(t, int64(1), lookups.Load())
	require.Equal(t, int64(1), dials.Load())
	require.Len(t, capture.records(), 1)
	require.Equal(t, "private test record", capture.records()[0].Body.GetStringValue())
}

// TestOTLPPrivateHTTPRejectsDestination verifies refusal before any credential transmission.
func TestOTLPPrivateHTTPRejectsDestination(t *testing.T) {
	config := otlpFixture(t, new(otlpCapture))
	config.allowPrivateHTTP = true
	for _, ep := range []string{
		"http://public.example:4319", "http://127.0.0.1:4319",
		"http://172.19.0.1:4319", "http://observability-edge:80",
		"http://observability-edge:4319/invalid", "http://user@observability-edge:4319",
		"http://observability-edge:4319?secret=x",
	} {
		t.Run(ep, func(t *testing.T) {
			config.endpoint = ep
			_, err := newOTLPRuntime(context.Background(), config)
			require.Error(t, err)
		})
	}
	for _, ips := range [][]string{
		{}, {"8.8.8.8"}, {"127.0.0.1"}, {"169.254.1.2"}, {"100.64.0.1"}, {"fc00::1"},
		{"172.19.0.10", "8.8.8.8"}, {"172.19.0.10", "172.19.0.11"},
	} {
		t.Run(strings.Join(ips, ","), func(t *testing.T) {
			var dials int
			guarded := privateOTLPDialContext(func(context.Context, string, string) ([]netip.Addr, error) {
				result := make([]netip.Addr, 0, len(ips))
				for _, ip := range ips {
					result = append(result, netip.MustParseAddr(ip))
				}
				return result, nil
			}, func(context.Context, string, string) (net.Conn, error) {
				dials++
				return nil, fmt.Errorf("must not dial")
			})
			_, err := guarded(context.Background(), "tcp", "observability-edge:4319")
			require.Error(t, err)
			require.Zero(t, dials)
		})
	}
}

// TestOTLPPrivateHTTPRedirectRefused runs the real exporter with an untrusted redirect.
func TestOTLPPrivateHTTPRedirectRefused(t *testing.T) {
	var redirected, attempted atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Add(1) }))
	t.Cleanup(target.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempted.Add(1)
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	config := otlpFixture(t, new(otlpCapture))
	config.endpoint = "http://observability-edge:4319"
	config.allowPrivateHTTP = true
	config.privateLookupIP = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("172.19.0.10")}, nil
	}
	config.privateDial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp4", server.Listener.Addr().String())
	}
	runtime, err := newOTLPRuntime(context.Background(), config)
	require.NoError(t, err)
	require.NoError(t, runtime.emit(zapcore.Entry{Level: zapcore.InfoLevel, Time: time.Now()}, nil))
	require.ErrorContains(t, runtime.shutdown(context.Background()), "application OTLP shutdown failed")
	require.Positive(t, attempted.Load())
	require.Zero(t, redirected.Load())
	require.Equal(t, uint64(1), runtime.stats().FailedExportRecords)
}
