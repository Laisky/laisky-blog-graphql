package cmd

import (
	"fmt"
	"strings"

	errors "github.com/Laisky/errors/v2"

	"github.com/Laisky/laisky-blog-graphql/library/db/postgres"
)

const mcpDatabaseConfigPrefix = "settings.db.mcp"

// mcpDatabaseRequiredKeys are the connection fields every configured MCP database needs.
// The password stays optional so trust, peer and certificate logins keep working.
var mcpDatabaseRequiredKeys = []string{"addr", "db", "user"}

// mcpDatabaseConfig is the resolved MCP PostgreSQL configuration.
type mcpDatabaseConfig struct {
	// Configured is false only when every settings.db.mcp field is absent or empty.
	Configured bool
	Dial       postgres.DialInfo
}

// loadMCPDatabaseConfig resolves settings.db.mcp as one group. A wholly absent
// group keeps the supported "no MCP database" mode; any supplied field makes
// the group configured, so a missing or blank sibling is a startup error rather
// than a silent loss of every database-backed MCP service. Errors name keys only.
func loadMCPDatabaseConfig(get configGetter) (mcpDatabaseConfig, error) {
	var (
		cfg     mcpDatabaseConfig
		values  = map[string]string{}
		invalid []string
	)
	for _, name := range []string{"addr", "db", "user", "pwd"} {
		key := mcpDatabaseConfigPrefix + "." + name
		value, ok := mcpDatabaseScalar(get(key))
		if !ok {
			invalid = append(invalid, key+" must be a string")
			continue
		}
		if value != "" {
			cfg.Configured = true
		}
		values[name] = value
	}
	if len(invalid) > 0 {
		return mcpDatabaseConfig{}, errors.New(strings.Join(invalid, "; "))
	}

	if !cfg.Configured {
		// No setting makes the MCP database mandatory: tool toggles only switch
		// tools on or off, and docs/manual/mcp.md documents database-backed tools
		// as unavailable without it. Deployments that need them (b1) enforce the
		// catalog in their readiness check.
		return cfg, nil
	}

	var missing []string
	for _, name := range mcpDatabaseRequiredKeys {
		if strings.TrimSpace(values[name]) == "" {
			missing = append(missing, mcpDatabaseConfigPrefix+"."+name)
		}
	}
	if len(missing) > 0 {
		return mcpDatabaseConfig{}, errors.Errorf("incomplete MCP database configuration: %s must be a non-empty string when any %s field is set",
			strings.Join(missing, ", "), mcpDatabaseConfigPrefix)
	}

	// The password is used verbatim: leading or trailing spaces may be part of it.
	cfg.Dial = postgres.DialInfo{
		Addr:   strings.TrimSpace(values["addr"]),
		DBName: strings.TrimSpace(values["db"]),
		User:   strings.TrimSpace(values["user"]),
		Pwd:    values["pwd"],
	}
	return cfg, nil
}

// mcpDatabaseScalar converts a configuration value the way GetString did, so
// existing numeric passwords keep working; maps and lists are rejected.
func mcpDatabaseScalar(raw any) (string, bool) {
	switch value := raw.(type) {
	case nil:
		return "", true
	case string:
		return value, true
	case []byte:
		return string(value), true
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return fmt.Sprint(value), true
	default:
		return "", false
	}
}

// validateMCPDatabaseConfig reports an incomplete or malformed MCP database group
// before any pool is opened or HTTP starts.
func validateMCPDatabaseConfig(get configGetter, errs *[]string) {
	if _, err := loadMCPDatabaseConfig(get); err != nil {
		appendValidationErrorf(errs, "%s", err.Error())
	}
}
