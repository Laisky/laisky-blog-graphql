package postgres

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

// acceptanceDial returns the disposable PostgreSQL named by FILEIO_TEST_POSTGRES_DSN, or skips.
func acceptanceDial(t *testing.T) DialInfo {
	t.Helper()
	dsn := os.Getenv("FILEIO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("FILEIO_TEST_POSTGRES_DSN is not set")
	}
	cfg, err := pgconn.ParseConfig(dsn)
	require.NoError(t, err)
	require.EqualValues(t, 5432, cfg.Port, "BuildDSN always dials port 5432")
	return DialInfo{Addr: cfg.Host, DBName: cfg.Database, User: cfg.User, Pwd: cfg.Password}
}

// openWithResolver opens one pool for dial whose host resolution is scripted by lookup.
func openWithResolver(t *testing.T, dial DialInfo, lookup pgconn.LookupFunc) *DB {
	t.Helper()
	cfg, err := pgx.ParseConfig(BuildDSN(dial))
	require.NoError(t, err)
	cfg.LookupFunc = lookup
	handle, err := prepareDB(t.Context(), stdlib.OpenDB(*cfg))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, handle.DB.Close()) })
	return handle
}

func TestPostgresStartupRecoversWhenTheHostnameBecomesResolvable(t *testing.T) {
	dial := acceptanceDial(t)
	address := dial.Addr
	dial.Addr = "postgres.compose.internal"
	lookups := 0
	start := time.Now()
	handle := openWithResolver(t, dial, func(ctx context.Context, host string) ([]string, error) {
		lookups++
		if lookups <= 4 { // Two pings: Docker DNS has not registered the alias yet.
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		return net.DefaultResolver.LookupHost(ctx, address)
	})

	var one int
	require.NoError(t, handle.DB.QueryRowContext(t.Context(), "SELECT 1").Scan(&one))
	require.Equal(t, 1, one)
	require.Less(t, time.Since(start), startupTimeout)
	t.Logf("recovered after %d lookups in %s", lookups, time.Since(start))
}

func TestPostgresStartupFailsImmediatelyForPermanentServerErrors(t *testing.T) {
	dial := acceptanceDial(t)
	for _, tc := range []struct {
		name string
		edit func(*DialInfo)
		code string
	}{
		{"invalid credentials", func(d *DialInfo) { d.Pwd += "-wrong" }, "28P01"},
		{"database does not exist", func(d *DialInfo) { d.DBName += "_missing" }, "3D000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := dial
			tc.edit(&bad)
			start := time.Now()
			handle, err := NewDB(t.Context(), bad)
			require.Nil(t, handle)
			var serverErr *pgconn.PgError
			require.ErrorAs(t, err, &serverErr)
			require.Equal(t, tc.code, serverErr.Code)
			require.ErrorContains(t, err, "after 1 attempt")
			require.NotContains(t, err.Error(), bad.Pwd)
			require.Less(t, time.Since(start), pingTimeout)
		})
	}
}

func TestPostgresPasswordlessDialKeepsTheConfiguredDatabase(t *testing.T) {
	user := os.Getenv("MCP_TEST_POSTGRES_TRUST_USER")
	database := os.Getenv("MCP_TEST_POSTGRES_TRUST_DB")
	if user == "" || database == "" {
		t.Skip("MCP_TEST_POSTGRES_TRUST_USER and MCP_TEST_POSTGRES_TRUST_DB name a role that logs in without a password")
	}
	dial := acceptanceDial(t)
	handle, err := NewDB(t.Context(), DialInfo{Addr: dial.Addr, DBName: database, User: user})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, handle.DB.Close()) })

	var current string
	require.NoError(t, handle.DB.QueryRowContext(t.Context(), "SELECT current_database()").Scan(&current))
	require.Equal(t, database, current)
}
