package mcp

import (
	"os"
	"strconv"
	"strings"
	"testing"

	sdkmemory "github.com/Laisky/go-utils/v6/agents/memory"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/auth/authtest"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
)

// BenchmarkFileIOPostgres runs ordinary 128-byte operations and a realistic
// 128-byte prompt through the public SDK/memory route on disposable PostgreSQL.
// SDK turns use bounded eight-turn sessions per tenant, so benchmark duration
// does not change the workload or hit the fixture's tenant quota. Use a quiet
// cluster for representative cluster-wide WAL bytes per operation.
func BenchmarkFileIOPostgres(b *testing.B) {
	const key, project = "fixture-benchmark", "bench"
	for _, name := range []string{"write", "delete", "rename", "sdk_turn"} {
		b.Run(name, func(b *testing.B) {
			service, makeSDK, _ := newAtomicMCPFixture(b, true)
			ctx := b.Context()
			auth, ok := files.AuthFromVerified(authtest.Verified(key))
			require.True(b, ok)
			newEngine := func(tenant string) *sdkmemory.StandardEngine {
				b.Helper()
				sdk, _ := makeSDK(tenant)
				engine, err := sdkmemory.NewEngine(sdk, sdkmemory.Config{})
				require.NoError(b, err)
				return engine
			}
			const turnsPerTenant = 8
			var engine *sdkmemory.StandardEngine
			if name == "sdk_turn" {
				engine = newEngine(key)
			}
			payload := strings.Repeat("example context ", 8)
			store := func(path string) {
				_, err := service.Write(ctx, auth, project, path, payload, "utf-8", 0, files.WriteModeTruncate)
				require.NoError(b, err)
			}
			store("/existing")
			measure := fileIOWALSample(b)
			i := 0
			for b.Loop() {
				switch name {
				case "write":
					store("/existing")
				case "delete":
					// Recreate outside the timed section; expected WAL still
					// includes both the setup and deletion.
					b.StopTimer()
					store("/delete")
					b.StartTimer()
					_, err := service.Delete(ctx, auth, project, "/delete", false)
					require.NoError(b, err)
				case "rename":
					from, to := "/existing", "/destination"
					if i%2 == 1 {
						from, to = to, from
					}
					_, err := service.Rename(ctx, auth, files.RenameRequest{Project: project, FromPath: from, ToPath: to})
					require.NoError(b, err)
				case "sdk_turn":
					if i > 0 && i%turnsPerTenant == 0 {
						// Client setup publishes no data and does not count
						// toward timed work or WAL. Keep the quota fixture as-is.
						b.StopTimer()
						engine = newEngine(key + "-" + strconv.Itoa(i/turnsPerTenant))
						b.StartTimer()
					}
					require.NoError(b, engine.AfterTurn(ctx, sdkmemory.AfterTurnInput{
						Project: project, SessionID: "session", TurnID: strconv.Itoa(i), UserID: "example",
						InputItems: []sdkmemory.ResponseItem{{Type: "message", Role: "user", Content: []sdkmemory.ResponseContentPart{
							{Type: "input_text", Text: payload},
						}}},
					}))
				}
				i++
			}
			measure()
		})
	}
}

func fileIOWALSample(b *testing.B) func() {
	b.Helper()
	cfg, err := pgx.ParseConfig(os.Getenv("FILEIO_TEST_POSTGRES_DSN"))
	require.NoError(b, err)
	db := stdlib.OpenDB(*cfg)
	b.Cleanup(func() { require.NoError(b, db.Close()) })
	var start string
	require.NoError(b, db.QueryRowContext(b.Context(), "SELECT pg_current_wal_insert_lsn()::text").Scan(&start))
	return func() {
		var bytes int64
		require.NoError(b, db.QueryRowContext(b.Context(), "SELECT (pg_current_wal_insert_lsn() - $1::pg_lsn)::bigint", start).Scan(&bytes))
		b.ReportMetric(float64(bytes)/float64(b.N), "wal-B/op")
	}
}
