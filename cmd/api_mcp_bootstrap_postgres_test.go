package cmd

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	logSDK "github.com/Laisky/go-utils/v6/log"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
	mcpmemory "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/rag"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/userrequests"
)

// bootstrapSchema is a fresh schema of FILEIO_TEST_POSTGRES_DSN with both
// MCP pools pointed at it. pgvector must already be installed in public.
type bootstrapSchema struct {
	name  string
	admin *sql.DB
	dsn   string
}

func newBootstrapSchema(t *testing.T) bootstrapSchema {
	t.Helper()
	dsn := os.Getenv("FILEIO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("FILEIO_TEST_POSTGRES_DSN is not set")
	}
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })

	name := fmt.Sprintf("mcp_bootstrap_%d", time.Now().UnixNano())
	_, err = admin.ExecContext(t.Context(), "CREATE SCHEMA "+name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := admin.ExecContext(context.Background(), "DROP SCHEMA "+name+" CASCADE")
		require.NoError(t, dropErr)
	})
	return bootstrapSchema{name: name, admin: admin, dsn: dsn}
}

// open returns both pools on the schema, tagged with the schema name so the
// test can count their backend sessions.
func (s bootstrapSchema) open(t *testing.T) (*sql.DB, *pgxpool.Pool) {
	t.Helper()
	cfg, err := pgx.ParseConfig(s.dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = s.name + ", public"
	cfg.RuntimeParams["application_name"] = s.name
	db := stdlib.OpenDB(*cfg)

	poolCfg, err := pgxpool.ParseConfig(s.dsn)
	require.NoError(t, err)
	poolCfg.ConnConfig.RuntimeParams["search_path"] = s.name + ", public"
	poolCfg.ConnConfig.RuntimeParams["application_name"] = s.name
	pool, err := pgxpool.NewWithConfig(t.Context(), poolCfg)
	require.NoError(t, err)
	return db, pool
}

func (s bootstrapSchema) exec(t *testing.T, query string) {
	t.Helper()
	_, err := s.admin.ExecContext(t.Context(), fmt.Sprintf(query, s.name))
	require.NoError(t, err)
}

// requireSessionsGone waits until no backend session of the schema's pools is left.
func (s bootstrapSchema) requireSessionsGone(t *testing.T, within time.Duration) {
	t.Helper()
	require.Eventually(t, func() bool {
		var n int
		err := s.admin.QueryRowContext(context.Background(),
			"SELECT count(*) FROM pg_stat_activity WHERE application_name = $1", s.name).Scan(&n)
		return err == nil && n == 0
	}, within, 50*time.Millisecond, "backend sessions of %s outlived shutdown", s.name)
}

func productionBootstrap(t *testing.T, db *sql.DB, pool *pgxpool.Pool, ragEnabled bool) mcpBootstrap {
	t.Helper()
	logger, _ := newObservedLogger(t)
	ragSettings := rag.LoadSettingsFromConfig()
	ragSettings.Enabled = ragEnabled
	return mcpBootstrap{
		DB:        db,
		CallLogDB: pool,
		RAG:       ragSettings,
		Files:     files.LoadSettingsFromConfig(),
		Memory:    mcpmemory.LoadSettingsFromConfig(),
		// The production defaults: file_io on, memory off.
		FileIOEnabled: true,
		ConfigGet:     newMapConfigGetter(map[string]any{}),
		Logger:        logger,
		Constructors:  defaultMCPServiceConstructors(),
	}
}

// runBootstrap runs one bootstrap the way runAPI does and shuts it down,
// returning the services and the bootstrap error.
func runBootstrap(t *testing.T, s bootstrapSchema, mutate func(*mcpBootstrap)) (*mcpServices, error) {
	t.Helper()
	db, pool := s.open(t)
	ctx, cancel := context.WithCancel(t.Context())
	in := productionBootstrap(t, db, pool, false)
	if mutate != nil {
		mutate(&in)
	}
	services, err := initMCPServices(ctx, in)

	cancel()
	closed := make(chan struct{})
	go func() {
		pool.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("pgx pool did not close after the bootstrap was canceled")
	}
	require.NoError(t, db.Close())
	s.requireSessionsGone(t, 10*time.Second)
	return services, err
}

// TestPostgresBootstrapBuildsEveryRequiredService is the healthy baseline on a
// real database: every required service is built, a restart over the same
// schema succeeds, and shutdown leaves no backend session behind.
func TestPostgresBootstrapBuildsEveryRequiredService(t *testing.T) {
	s := newBootstrapSchema(t)

	for attempt := range 2 {
		services, err := runBootstrap(t, s, nil)
		require.NoError(t, err, "bootstrap %d", attempt)
		require.NotNil(t, services.AskUser)
		require.NotNil(t, services.CallLog)
		require.NotNil(t, services.UserRequests)
		require.NotNil(t, services.Files)
		require.NotNil(t, services.FileManager)
		require.NotNil(t, services.Memory)
		require.Nil(t, services.RAG, "extract_key_info stays off unless enabled")
		require.Nil(t, services.UserRequestImages, "image support needs object storage")
	}
	var tables int
	require.NoError(t, s.admin.QueryRowContext(t.Context(),
		"SELECT count(*) FROM pg_tables WHERE schemaname = $1 AND tablename IN ('mcp_files', 'turn_guards', 'mcp_user_requests', 'mcp_call_logs')",
		s.name).Scan(&tables))
	require.Equal(t, 4, tables, "the services must have migrated the isolated schema")

	services, err := runBootstrap(t, s, func(in *mcpBootstrap) { in.RAG.Enabled = true })
	require.NoError(t, err)
	require.NotNil(t, services.RAG)
}

// TestPostgresBootstrapFailsClosedOnARealSchemaFault injects schema faults the
// constructors really hit (a view where a table belongs). Before the fix these
// errors were logged and the server kept running without the service.
func TestPostgresBootstrapFailsClosedOnARealSchemaFault(t *testing.T) {
	cases := []struct {
		name    string
		fault   string
		tools   func(*mcpBootstrap)
		message string
	}{
		{"FileIO with file_io on", "CREATE VIEW %s.mcp_files AS SELECT 1 AS id", nil, "initialize FileIO service"},
		{"FileIO with only memory on", "CREATE VIEW %s.mcp_files AS SELECT 1 AS id",
			func(in *mcpBootstrap) { in.FileIOEnabled, in.MemoryEnabled = false, true }, "initialize FileIO service"},
		{"memory with memory on", "CREATE VIEW %s.turn_guards AS SELECT 1 AS id",
			func(in *mcpBootstrap) { in.MemoryEnabled = true }, "initialize memory service"},
		{"user_requests", "CREATE VIEW %s.mcp_user_requests AS SELECT 1 AS id", nil, "initialize user_requests service"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newBootstrapSchema(t)
			s.exec(t, tc.fault)

			// Repeated failed starts, as a supervisor restarting the process
			// would produce, must each fail the same way and leak nothing.
			for attempt := range 3 {
				services, err := runBootstrap(t, s, tc.tools)
				require.Error(t, err, "attempt %d", attempt)
				require.ErrorContains(t, err, tc.message)
				require.Nil(t, services)
				t.Logf("attempt %d: %v", attempt, err)
			}
		})
	}
}

// TestPostgresBootstrapKeepsExplicitToolOptOuts keeps the previous behavior
// for a tool the operator disabled: its service failure is logged, the rest of
// the catalog starts.
func TestPostgresBootstrapKeepsExplicitToolOptOuts(t *testing.T) {
	t.Run("memory off", func(t *testing.T) {
		s := newBootstrapSchema(t)
		s.exec(t, "CREATE VIEW %s.turn_guards AS SELECT 1 AS id")
		services, err := runBootstrap(t, s, nil)
		require.NoError(t, err)
		require.Nil(t, services.Memory)
		require.NotNil(t, services.Files)
	})
	t.Run("file_io and memory off", func(t *testing.T) {
		s := newBootstrapSchema(t)
		s.exec(t, "CREATE VIEW %s.mcp_files AS SELECT 1 AS id")
		services, err := runBootstrap(t, s, func(in *mcpBootstrap) { in.FileIOEnabled = false })
		require.NoError(t, err)
		require.Nil(t, services.Files)
		require.Nil(t, services.FileManager)
		require.Nil(t, services.Memory)
		require.NotNil(t, services.AskUser)
		require.NotNil(t, services.CallLog)
		require.NotNil(t, services.UserRequests)
	})
}

// TestPostgresBootstrapToleratesMissingImageSupport keeps image attachments
// optional: they depend on object storage, not on PostgreSQL.
func TestPostgresBootstrapToleratesMissingImageSupport(t *testing.T) {
	s := newBootstrapSchema(t)
	services, err := runBootstrap(t, s, func(in *mcpBootstrap) {
		in.Constructors.UserRequestImages = func(context.Context, *userrequests.Service, logSDK.Logger) (*userrequests.ImageManager, error) {
			return nil, fmt.Errorf("object storage unreachable")
		}
	})
	require.NoError(t, err)
	require.Nil(t, services.UserRequestImages)
	require.NotNil(t, services.Memory)
}
