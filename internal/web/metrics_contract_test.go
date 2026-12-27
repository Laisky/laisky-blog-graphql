package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

func TestBoundedWebMetrics(t *testing.T) {
	oldRegisterer, oldGatherer := prometheus.DefaultRegisterer, prometheus.DefaultGatherer
	registry := prometheus.NewRegistry()
	prometheus.DefaultRegisterer, prometheus.DefaultGatherer = registry, registry
	t.Cleanup(func() { prometheus.DefaultRegisterer, prometheus.DefaultGatherer = oldRegisterer, oldGatherer })
	router := gin.New()
	sites := buildSiteConfigSet([]SiteConfig{{ID: "mcp", Hosts: []string{"mcp.example.test"}}}, SiteConfig{})
	if err := enableWebMetrics(router, sites, "https://public.example.test"); err != nil {
		t.Fatal(err)
	}
	router.GET("/files/:id", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	for _, tc := range []struct{ path, host string }{
		{"/files/synthetic-private-one", "mcp.example.test:443"},
		{"/files/synthetic-private-two", "public.example.test"},
		{"/files/synthetic-private-three", "synthetic-untrusted-host.test"},
		{"/synthetic-private-unmatched", "synthetic-untrusted-host.test"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Host = tc.host
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != http.StatusOK && res.Code != http.StatusNotFound {
			t.Fatalf("unexpected status %d", res.Code)
		}
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	if rec.Code != 200 || strings.Contains(body, "synthetic-") || !strings.Contains(body, `url="/files/:id"`) || !strings.Contains(body, `url="unmatched"`) || !strings.Contains(body, `host="mcp.example.test"`) || !strings.Contains(body, `host="public.example.test"`) || !strings.Contains(body, `host="other"`) {
		t.Fatal("metrics labels not bounded by configured router and public origin")
	}
}
