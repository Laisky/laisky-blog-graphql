package telegram

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	alertFingerprintVersion  = "telegram-alert-v1"
	maxFingerprintFieldBytes = 512
	maxFingerprintFields     = 256
)

// fingerprintIdentityFields contains intentionally stable, meaningful labels.
// Unlisted fields (e.g. task_id, request_id, timestamps, stack traces, host
// container IDs and complete URLs) do not participate in identity.
var fingerprintIdentityFields = []string{
	"source_service", "origin_service", "service.name", "service", "service_name",
	"error_code", "error_kind", "error.type", "exception.type",
	"stage", "category", "worker_stage", "worker_category", "caller_stage",
	"caller_phase", "effective_worker_stage", "event", "result_status",
	"operation", "route", "http.route", "method", "http.request.method",
	"status_code", "upstream_status", "http.response.status_code",
	"target_scheme", "target_hostname", "final_scheme", "final_hostname",
	"environment", "deployment.environment.name", "dependency", "component",
	"provider", "model", "target_service", "resource", "resource_type", "cluster", "region", "job_name", "task_type",
}

// semanticAlertFingerprint accepts the unambiguous Go Utils logger envelope.
// Opaque/ambiguous alerts intentionally retain the old unsuppressed behavior.
func semanticAlertFingerprint(msg string) string {
	lines := strings.SplitN(msg, "\n", 5)
	if len(lines) != 5 {
		return ""
	}
	logger, ok := framedAlertField(lines[0], "logger: ")
	if !ok || logger == "" {
		return ""
	}
	timestamp, ok := framedAlertField(lines[1], "time: ")
	if !ok {
		return ""
	}
	if _, err := time.Parse(time.RFC3339Nano, timestamp); err != nil {
		return ""
	}
	level, ok := framedAlertField(lines[2], "level: ")
	if !ok || !alertIncidentLevel(level) {
		return ""
	}
	message, ok := framedAlertField(lines[3], "message: ")
	if !ok || message == "" {
		return ""
	}
	fields, ok := strictAlertFields(lines[4])
	if !ok {
		return ""
	}
	family, ok := canonicalAlertError(fields)
	if !ok {
		return ""
	}
	parts := []string{alertFingerprintVersion, "logger", logger, "level", level, "message", message, "family", family}
	parts, ok = appendAlertURLIdentity(parts, fields)
	if !ok {
		return ""
	}
	for _, field := range fingerprintIdentityFields {
		raw, exists := fields[field]
		if !exists {
			continue
		}
		value, valid := stableAlertField(field, raw)
		if !valid {
			// A present but ambiguous semantic field is not safe to ignore.
			return ""
		}
		parts = append(parts, field, value)
	}
	return hashAlertParts(parts...)
}

// appendAlertURLIdentity preserves the destination of an absolute URL even when
// a separate route label is present. Only bounded canonical authority fields
// enter the hash. Unknown URL-only paths or query-dependent targets bypass
// deduplication rather than suppressing a distinct incident.
func appendAlertURLIdentity(parts []string, fields map[string]json.RawMessage) ([]string, bool) {
	rawField, exists := fields["url"]
	if !exists {
		return parts, true
	}
	if len(rawField) == 0 || rawField[0] != '"' {
		return nil, false
	}
	raw := alertString(fields, "url")
	if raw == "" {
		return parts, true
	}
	if len(raw) > 4096 {
		return nil, false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.Opaque != "" {
		return nil, false
	}
	hasRoute := alertString(fields, "route") != "" || alertString(fields, "http.route") != ""
	hasTarget := alertString(fields, "target_hostname") != "" || alertString(fields, "final_hostname") != ""
	if parsed.IsAbs() || parsed.Host != "" {
		var ok bool
		parts, ok = appendAlertAuthority(parts, parsed)
		if !ok {
			return nil, false
		}
	} else if !strings.HasPrefix(parsed.Path, "/") {
		return nil, false
	}
	if !hasTarget && (parsed.RawQuery != "" || parsed.Fragment != "") {
		return nil, false
	}
	if !hasRoute && !hasTarget {
		if parsed.Path != "/api/status" || parsed.RawPath != "" {
			return nil, false
		}
		parts = append(parts, "route", "/api/status")
	}
	return parts, true
}

func appendAlertAuthority(parts []string, parsed *url.URL) ([]string, bool) {
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if (scheme != "http" && scheme != "https") || host == "" || len(host) > 253 || strings.ContainsAny(host, " \t\r\n%") {
		return nil, false
	}
	port := parsed.Port()
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n <= 0 || n > 65535 {
			return nil, false
		}
		if (scheme == "http" && n == 80) || (scheme == "https" && n == 443) {
			port = ""
		} else {
			port = strconv.Itoa(n)
		}
	}
	parts = append(parts, "url_scheme", scheme, "url_target", host, "url_port", port)
	return parts, true
}

// framedAlertField reads the exact legacy framing without guessing ambiguous
// multiline or embedded backtick boundaries. Literal Telegram text is separate.
func framedAlertField(line, prefix string) (string, bool) {
	value, ok := strings.CutPrefix(line, prefix+"\x60")
	if !ok || !strings.HasSuffix(value, "\x60") {
		return "", false
	}
	value = strings.TrimSuffix(value, "\x60")
	return value, len(value) <= maxFingerprintFieldBytes && !strings.ContainsRune(value, '\x60')
}

// alertIncidentLevel limits semantic grouping to actual incident alerts.
func alertIncidentLevel(level string) bool {
	switch level {
	case "warn", "error", "dpanic", "panic", "fatal":
		return true
	default:
		return false
	}
}

// strictAlertFields rejects ambiguous root keys instead of letting JSON's
// duplicate-field last-wins policy decide whether two real incidents are equal.
// The full alert has already passed the receiver's bounded UTF-8 validation.
func strictAlertFields(body string) (map[string]json.RawMessage, bool) {
	decoder := json.NewDecoder(strings.NewReader(body))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil || len(fields) >= maxFingerprintFields {
			return nil, false
		}
		key, ok := token.(string)
		if !ok {
			return nil, false
		}
		if _, exists := fields[key]; exists {
			return nil, false
		}
		var raw json.RawMessage
		if err = decoder.Decode(&raw); err != nil {
			return nil, false
		}
		fields[key] = raw
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, false
	}
	if _, err = decoder.Token(); err != io.EOF {
		return nil, false
	}
	return fields, true
}

// stableAlertField only accepts bounded strings and well-formed HTTP status
// codes. It preserves distinct numeric codes rather than stripping all digits.
func stableAlertField(key string, raw json.RawMessage) (string, bool) {
	var value string
	switch key {
	case "status_code", "upstream_status", "http.response.status_code":
		if err := json.Unmarshal(raw, &value); err != nil {
			value = string(raw)
		}
		code, err := strconv.Atoi(value)
		if err != nil || code < 100 || code > 599 {
			return "", false
		}
		return strconv.Itoa(code), true
	default:
		if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &value) != nil || len(value) > maxFingerprintFieldBytes {
			return "", false
		}
	}
	switch key {
	case "target_hostname", "final_hostname", "target_scheme", "final_scheme":
		value = strings.ToLower(strings.TrimSuffix(value, "."))
	}
	return value, true
}

// alertString reads a string field for a known error template.
func alertString(fields map[string]json.RawMessage, key string) string {
	var value string
	_ = json.Unmarshal(fields[key], &value)
	return value
}

// canonicalAlertError preserves exact short error detail by default. Only
// well-known typed renderer failures normalize their volatile diagnostic tail.
// In particular, a broad render_failed code by itself is not an error family.
func canonicalAlertError(fields map[string]json.RawMessage) (string, bool) {
	if raw, exists := fields["error"]; exists && (len(raw) == 0 || raw[0] != '"') {
		return "", false
	}
	rawError := alertString(fields, "error")
	if alertString(fields, "stage") == "render" && alertString(fields, "error_code") == "render_failed" {
		if strings.HasPrefix(rawError, "crawler render: render_failed: initialize isolated renderer browser: chrome failed to start:") &&
			((strings.Contains(rawError, "failed to create new OS thread") && strings.Contains(rawError, "errno=11)")) ||
				strings.Contains(rawError, "pthread_create: Resource temporarily unavailable (11)")) {
			return "renderer-start-thread-resource-exhaustion", true
		}
	}
	if rawError != "" && len(rawError) <= maxFingerprintFieldBytes {
		// Exact matching of error detail is a deliberately conservative fallback;
		// the detail is hashed with other fields, never persisted or logged.
		return "detail:" + rawError, true
	}
	if rawError == "" {
		if typed := alertString(fields, "error.type"); typed != "" && typed != "unknown" && len(typed) <= maxFingerprintFieldBytes {
			return "type:" + typed, true
		}
	}
	return "", false
}

// cloudIncidentFingerprint keeps each stable GCP incident and its meaningful
// state separate. Test Connection and unknown-state messages are never hidden.
func cloudIncidentFingerprint(incident *cloudMonitoringIncident, env string) string {
	if incident == nil || !cloudMonitoringIncidentIDPattern.MatchString(incident.IncidentID) {
		return ""
	}
	state := incident.stateLabel()
	if state != "OPEN" && state != "RESOLVED" {
		return ""
	}
	parts := []string{alertFingerprintVersion, "gcp", env, incident.ScopingProjectID, incident.IncidentID,
		state, strings.ToUpper(strings.TrimSpace(incident.Severity)), incident.PolicyName,
		incident.ConditionName, incident.ResourceDisplayName}
	for _, part := range parts {
		if len(part) > maxFingerprintFieldBytes {
			return ""
		}
	}
	return hashAlertParts(parts...)
}

// hashAlertParts uses length framing to avoid concatenation collisions.
func hashAlertParts(parts ...string) string {
	var framed strings.Builder
	for _, part := range parts {
		framed.WriteString(strconv.Itoa(len(part)))
		framed.WriteByte(':')
		framed.WriteString(part)
	}
	digest := sha256.Sum256([]byte(framed.String()))
	return hex.EncodeToString(digest[:])
}
