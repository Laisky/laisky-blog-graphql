package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/library/db/postgres"
)

const testMCPPassword = "s3cret-value"

// withMCPDatabase nests fields under settings.db.mcp and tools under settings.mcp.tools.
func withMCPDatabase(fields map[string]any, tools map[string]any) configGetter {
	settings := map[string]any{}
	if fields != nil {
		settings["db"] = map[string]any{"mcp": fields}
	}
	if tools != nil {
		settings["mcp"] = map[string]any{"tools": tools}
	}
	return newMapConfigGetter(map[string]any{"settings": settings})
}

func TestMCPDatabaseConfigAcceptsCompleteAndAbsentGroups(t *testing.T) {
	for _, tc := range []struct {
		name   string
		get    configGetter
		want   mcpDatabaseConfig
		reason string
	}{
		{
			name: "complete configuration",
			get:  withMCPDatabase(map[string]any{"addr": "postgres", "db": "mcp", "user": "mcp", "pwd": testMCPPassword}, nil),
			want: mcpDatabaseConfig{Configured: true, Dial: postgres.DialInfo{Addr: "postgres", DBName: "mcp", User: "mcp", Pwd: testMCPPassword}},
		},
		{
			name:   "passwordless login",
			get:    withMCPDatabase(map[string]any{"addr": "postgres", "db": "mcp", "user": "mcp"}, nil),
			want:   mcpDatabaseConfig{Configured: true, Dial: postgres.DialInfo{Addr: "postgres", DBName: "mcp", User: "mcp"}},
			reason: "trust, peer and certificate logins have no password",
		},
		{
			name: "numeric password as YAML parses it",
			get:  withMCPDatabase(map[string]any{"addr": "postgres", "db": "mcp", "user": "mcp", "pwd": 1234}, nil),
			want: mcpDatabaseConfig{Configured: true, Dial: postgres.DialInfo{Addr: "postgres", DBName: "mcp", User: "mcp", Pwd: "1234"}},
		},
		{
			name: "surrounding spaces in names are trimmed, the password is kept verbatim",
			get:  withMCPDatabase(map[string]any{"addr": " postgres ", "db": "mcp\n", "user": "\tmcp", "pwd": " pass "}, nil),
			want: mcpDatabaseConfig{Configured: true, Dial: postgres.DialInfo{Addr: "postgres", DBName: "mcp", User: "mcp", Pwd: " pass "}},
		},
		{name: "wholly absent group", get: withMCPDatabase(nil, nil)},
		{name: "every field empty", get: withMCPDatabase(map[string]any{"addr": "", "db": "", "user": "", "pwd": ""}, nil)},
		{
			name:   "database-backed tools enabled without a database",
			get:    withMCPDatabase(nil, map[string]any{"extract_key_info": map[string]any{"enabled": true}, "memory": map[string]any{"enabled": true}}),
			reason: "tool toggles do not make the database mandatory; the tools stay unavailable as documented",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := loadMCPDatabaseConfig(tc.get)
			require.NoError(t, err, tc.reason)
			require.Equal(t, tc.want, got)
			require.NoError(t, validateStartupConfigWithGetter(tc.get))
		})
	}
}

func TestMCPDatabaseConfigRejectsPartialOrMalformedGroups(t *testing.T) {
	full := func() map[string]any {
		return map[string]any{"addr": "postgres", "db": "mcp", "user": "mcp", "pwd": testMCPPassword}
	}
	type testCase struct {
		name    string
		get     configGetter
		missing []string
	}
	var cases []testCase
	// Every combination of a missing or blank required field, with the others present.
	for _, blank := range []any{nil, "", "   ", "\t\n"} {
		for mask := 1; mask < 1<<len(mcpDatabaseRequiredKeys); mask++ {
			fields := full()
			var missing []string
			for i, key := range mcpDatabaseRequiredKeys {
				if mask&(1<<i) != 0 {
					fields[key] = blank
					missing = append(missing, "settings.db.mcp."+key)
				}
			}
			if mask == 1<<len(mcpDatabaseRequiredKeys)-1 && blank == nil {
				// Only the password remains: covered by the password-only case below.
				continue
			}
			cases = append(cases, testCase{name: "missing " + joinNames(missing), get: withMCPDatabase(fields, nil), missing: missing})
		}
	}
	cases = append(cases,
		testCase{
			name:    "password only",
			get:     withMCPDatabase(map[string]any{"pwd": testMCPPassword}, nil),
			missing: []string{"settings.db.mcp.addr", "settings.db.mcp.db", "settings.db.mcp.user"},
		},
		testCase{
			name:    "address and user without database (the review's example)",
			get:     withMCPDatabase(map[string]any{"addr": "postgres", "user": "mcp", "pwd": testMCPPassword}, nil),
			missing: []string{"settings.db.mcp.db"},
		},
		testCase{
			name:    "structured value where a string belongs",
			get:     withMCPDatabase(map[string]any{"addr": map[string]any{"host": "postgres"}, "db": "mcp", "user": "mcp", "pwd": testMCPPassword}, nil),
			missing: []string{"settings.db.mcp.addr must be a string"},
		},
	)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadMCPDatabaseConfig(tc.get)
			require.Error(t, err)
			startupErr := validateStartupConfigWithGetter(tc.get)
			require.Error(t, startupErr, "startup validation must refuse the group before any pool opens")
			for _, key := range tc.missing {
				require.ErrorContains(t, err, key)
				require.ErrorContains(t, startupErr, key)
			}
			require.NotContains(t, startupErr.Error(), testMCPPassword, "errors must never echo the password")
		})
	}
}

// joinNames shortens setting keys for subtest names.
func joinNames(keys []string) string {
	out := ""
	for i, key := range keys {
		if i > 0 {
			out += "+"
		}
		out += key[len("settings.db.mcp."):]
	}
	return out
}
