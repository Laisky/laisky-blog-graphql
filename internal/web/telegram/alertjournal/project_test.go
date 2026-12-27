package alertjournal

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProjectOnlyKnownFields(t *testing.T) {
	prefix := "x >>>>>>>>>>>>>>>>>> \nlogger: \x60go-ramjet.run_dynamic_web_crawler.verified_crawler_task\x60\ntime: \x602026-12-26T10:55:21Z\x60\nlevel: \x60error\x60\nmessage: \x60SECRET\x60\n"
	e := Project(prefix + `{"upstream_status":419,"error":"Invalid http status code or phrase (-32602) SECRET","target_hostname":"SECRET","trace_id":"SECRET"}`)
	require.Equal(t, "renderer_invalid_http_status", e.Family)
	require.Equal(t, 419, e.Status)
	require.Equal(t, "go-ramjet", e.Service)
	ambiguous := Project(prefix + `{"upstream_status":419,"upstream_status":429}`)
	require.Zero(t, ambiguous.Status)
	require.Empty(t, Project(prefix+`{"error":"SECRET"}`).Family)
	require.Equal(t, "opaque", Project(strings.Repeat("SECRET", 100)).Kind)
	_, a := CloudEvent("one", "id", "OPEN", "CRITICAL")
	_, b := CloudEvent("one", "id", "OPEN", "CRITICAL")
	_, c := CloudEvent("one", "id", "RESOLVED", "CRITICAL")
	require.Equal(t, a, b)
	require.NotEqual(t, a, c)
}
