package postgres

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestBuildDSN_SSLModeNotDisabled(t *testing.T) {
	t.Parallel()

	dsn := BuildDSN(DialInfo{
		Addr:   "db.example.com",
		DBName: "testdb",
		User:   "user",
		Pwd:    "pass",
	})

	require.NotContains(t, dsn, "sslmode=disable",
		"DSN must not use sslmode=disable; database connections should use TLS")
	require.True(t, strings.Contains(dsn, "sslmode=prefer") ||
		strings.Contains(dsn, "sslmode=require") ||
		strings.Contains(dsn, "sslmode=verify-full"),
		"DSN should use sslmode=prefer, require, or verify-full")
}

func TestBuildDSN_ContainsAllFields(t *testing.T) {
	t.Parallel()

	dsn := BuildDSN(DialInfo{
		Addr:   "myhost",
		DBName: "mydb",
		User:   "myuser",
		Pwd:    "mypass",
	})

	require.Contains(t, dsn, "host=myhost")
	require.Contains(t, dsn, "dbname=mydb")
	require.Contains(t, dsn, "user=myuser")
	require.Contains(t, dsn, "password=mypass")
}

func TestBuildDSN_KeepsSimpleValuesUnchanged(t *testing.T) {
	t.Parallel()

	require.Equal(t,
		"host=myhost user=myuser password=mypass dbname=mydb port=5432 sslmode=prefer TimeZone=UTC",
		BuildDSN(DialInfo{Addr: "myhost", DBName: "mydb", User: "myuser", Pwd: "mypass"}))
}

func TestBuildDSN_RoundTripsValuesThatNeedQuoting(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		dial DialInfo
	}{
		{"passwordless authentication", DialInfo{Addr: "db", DBName: "mcp", User: "mcp"}},
		{"password with a space", DialInfo{Addr: "db", DBName: "mcp", User: "mcp", Pwd: "correct horse"}},
		{"password with quote and backslash", DialInfo{Addr: "db", DBName: "mcp", User: "mcp", Pwd: `it's\a"test`}},
		{"database name with a space", DialInfo{Addr: "db", DBName: "mcp data", User: "mcp", Pwd: "x"}},
		{"unix socket directory", DialInfo{Addr: "/var/run/postgresql", DBName: "mcp", User: "mcp", Pwd: "x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := pgconn.ParseConfig(BuildDSN(tc.dial))
			require.NoError(t, err)
			require.Equal(t, tc.dial.Addr, cfg.Host)
			require.Equal(t, tc.dial.DBName, cfg.Database)
			require.Equal(t, tc.dial.User, cfg.User)
			require.Equal(t, tc.dial.Pwd, cfg.Password)
			require.EqualValues(t, 5432, cfg.Port)
			require.Equal(t, "UTC", cfg.RuntimeParams["TimeZone"])
		})
	}
}
