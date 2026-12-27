package alertjournal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strconv"
	"strings"
)

const separator = " >>>>>>>>>>>>>>>>>> \n"

// Project converts only known operational labels and error families. It keeps
// no caller-supplied free text, stack, target URL, identifier, credential or
// arbitrary field value. Unknowns remain visible as metadata-only events.
func Project(complete string) Event {
	e := Event{Kind: "opaque", Bytes: len(complete)}
	_, body, ok := strings.Cut(complete, separator)
	if !ok {
		return e
	}
	lines := strings.SplitN(body, "\n", 5)
	if len(lines) != 5 {
		return e
	}
	logger, ok := frame(lines[0], "logger: ")
	if !ok {
		return e
	}
	level, ok := frame(lines[2], "level: ")
	if !ok {
		return e
	}
	switch level {
	case "debug", "info", "warn", "error", "dpanic", "panic", "fatal":
		e.Level = level
	}
	e.Kind = "structured"
	switch {
	case strings.HasPrefix(logger, "go-ramjet."):
		e.Service = "go-ramjet"
	case strings.HasPrefix(logger, "one-api."):
		e.Service = "one-api"
	case strings.HasPrefix(logger, "laisky-blog-graphql."):
		e.Service = "graphql"
	case strings.HasPrefix(logger, "python-ramjet."):
		e.Service = "python-ramjet"
	case strings.HasPrefix(logger, "go-utils."):
		e.Service = "go-utils"
	}
	if logger == "go-ramjet.run_dynamic_web_crawler.verified_crawler_task" {
		e.Category = "verified_crawler_task"
	}
	fields, valid := journalFields(lines[4])
	if !valid {
		return e
	}
	str := func(key string) string { var v string; _ = json.Unmarshal(fields[key], &v); return v }
	switch str("source_service") {
	case "go-ramjet", "one-api", "python-ramjet", "graphql", "laisky-blog-graphql", "go-utils":
		e.Service = str("source_service")
	}
	for _, key := range []string{"error_code", "category", "error_kind"} {
		switch str(key) {
		case "render_failed", "fetch_failed", "timeout", "connection_refused", "invalid_request", "upstream_error", "unknown", "dependency_unavailable", "rate_limited":
			if e.Category == "" {
				e.Category = str(key)
			}
		}
	}
	for _, key := range []string{"upstream_status", "status_code", "http.response.status_code"} {
		v := str(key)
		if v == "" {
			v = string(fields[key])
		}
		if n, err := strconv.Atoi(v); err == nil && n >= 100 && n <= 599 {
			e.Status = n
			break
		}
	}
	raw := str("error")
	switch {
	case strings.Contains(raw, "Invalid http status code or phrase (-32602)"):
		e.Family = "renderer_invalid_http_status"
	case strings.Contains(raw, "chrome failed to start:") && (strings.Contains(raw, "pthread_create: Resource temporarily unavailable (11)") || (strings.Contains(raw, "failed to create new OS thread") && strings.Contains(raw, "errno=11)"))):
		e.Family = "renderer_thread_resource_exhaustion"
	case strings.Contains(raw, "connect: connection refused"):
		e.Family = "connection_refused"
	case strings.Contains(raw, "context deadline exceeded"):
		e.Family = "deadline_exceeded"
	case strings.Contains(raw, "context canceled"):
		e.Family = "caller_canceled"
	}
	return e
}

func frame(line, prefix string) (string, bool) {
	v, ok := strings.CutPrefix(line, prefix+"\x60")
	if !ok || !strings.HasSuffix(v, "\x60") {
		return "", false
	}
	v = strings.TrimSuffix(v, "\x60")
	return v, len(v) <= 256 && !strings.ContainsRune(v, '\x60')
}

// CloudEvent projects the typed incident without retaining any raw message,
// project, policy/resource name, URL, or incident identifier. Exact retries of
// an identified incident/state are deduplicated using an internal hash.
func CloudEvent(complete, incidentID, state, severity string) (Event, string) {
	e := Event{Kind: "cloud_monitoring", Service: "gcp", Bytes: len(complete)}
	switch state {
	case "OPEN", "RESOLVED", "TEST":
		e.Category = state
	}
	switch strings.ToUpper(strings.TrimSpace(severity)) {
	case "CRITICAL", "ERROR", "WARNING", "INFO":
		e.Level = strings.ToUpper(strings.TrimSpace(severity))
	}
	if incidentID == "" || (state != "OPEN" && state != "RESOLVED") {
		return e, ""
	}
	h := sha256.Sum256([]byte("cloud-v1:" + strconv.Itoa(len(incidentID)) + ":" + incidentID + ":" + state + ":" + complete))
	return e, hex.EncodeToString(h[:])
}

// journalFields rejects ambiguous duplicate keys and trailing data. Bound the
// number of fields independently of the transport's existing byte budget.
func journalFields(body string) (map[string]json.RawMessage, bool) {
	decoder := json.NewDecoder(strings.NewReader(body))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, false
	}
	out := make(map[string]json.RawMessage)
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil || len(out) >= 256 {
			return nil, false
		}
		name, ok := key.(string)
		if !ok {
			return nil, false
		}
		if _, exists := out[name]; exists {
			return nil, false
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return nil, false
		}
		out[name] = value
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, false
	}
	if _, err = decoder.Token(); err != io.EOF {
		return nil, false
	}
	return out, true
}
