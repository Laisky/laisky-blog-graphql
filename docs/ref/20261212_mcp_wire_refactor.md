# MCP wire behavior and performance, December 12, 2026

This is the follow-up to the retired PageIndex cleanup in
[Blog GraphQL #115](https://github.com/Laisky/laisky-blog-graphql/pull/115).
The comparison baseline is the existing PR head
`79bad00090654ea9cd7f395aed8150e5d73c75d4`, not master. The earlier engine
removal is not included in the reduction reported below.

## What changed and what did not

- The SDK returns typed `tools/list` results. Apply a verified caller's
  discovery preferences after pagination, before serialization. The SDK
  still handles IDs, schemas, order, metadata, and transport encoding. Do not
  use the SDK's call-time tool filter for this presentation-only preference:
  clients can still call a known tool. Maintain the historical 64 KiB
  preference cutoff by using bytes already counted at the HTTP boundary.
- An actual HTTP test reproduced `9007199254740993` returning as
  `9007199254740992` only when preferences removed a tool. The no-preference
  control retained the original ID. The typed hook now preserves it for both.
- Register configured adapters through one invocation wrapper for direct
  calls and pipeline steps. Keep the same per-tool charges, request audit
  records, and verified-credential checks. Hidden tools are not confused with
  tools absent from the deployed configuration.
- Skip hook payload encoding only when the corresponding log level is
  disabled. The counting-marshaler test went from two unnecessary encodes to
  zero, and verifies that switching log levels restores the enabled logs.
- There are no schema changes, migrations, new providers, or storage
  changes in this follow-up. Retired PageIndex remains unavailable; existing
  files, versions, Memory, and the default-project overlay are unchanged.
- In the five production files changed by the refactor, the baseline has
  1,698 physical lines. The candidate removes roughly 26% of those lines.
  This is a reduction in the MCP server glue, not in the entire repository.
  The HTTP test suite adds separate code.

## Local acceptance

| Surface | Evidence |
| --- | --- |
| Discovery | Real TCP clients exercise 2025-06-18 and 2025-11-25 sessions and 2026-07-28 stateless requests. Cover sorting, schema equality, cache metadata, caller-specific and public catalogs, chunked/oversized inputs, direct calls to hidden tools, and exact JSON-RPC IDs. |
| FileIO | Create, stat, read, list, index, search, rename, delete, list/read/restore history, reject stale versions, isolate tenants. Also run the existing actual PostgreSQL snapshot/commit, quota, replay, and SDK contract cases. |
| Memory | Run before/after turn, retry, maintenance, directory summaries, invalid input, and existing persistence/atomicity regressions. |
| Human interaction and pipelines | A fixture answers a genuine pending question; directives deliver once to the matching caller; real pipelines exercise dispatch and the existing nested and parallel audit/charge contracts. |
| Search, extraction, and fetch | Local search/embedding fixtures and real pgvector cover paid calls without spending credits. The existing real Redis/worker integration covers web fetch, failures, and billing. Anonymous fetch returns 401 before any queue, audit, or billing effect. |

The real Redis/worker test previously expected HTTP 200 plus a tool error
for missing auth. The untouched baseline already returns HTTP 401 with a
Bearer challenge. The updated test checks this current contract and verifies
that anonymous requests do not reach the worker or billing. No production
authentication logic was changed.

Run the lightweight tests with `go test ./internal/mcp`. For full local
integration coverage, set `FILEIO_TEST_POSTGRES_DSN` to an isolated test
database with pgvector and `CRAWLER_SERVICE_TEST_WORKER_BINARY` to the
compiled sibling Ramjet worker fixture. See the comments on
`TestMCPWebFetchServicePath` for the worker requirement. These integrations
and benchmarks are deliberately not added to the automatic fast CI list.

## Before and after timing

Twelve interleaved baseline/candidate pairs, 140 ms per benchmark subcase,
Go 1.27.5, Linux amd64, Ryzen 7 5700G, one CPU pinned with `taskset` and
`GOMAXPROCS=1`. Both binaries include the same test harness, use loopback
TCP and an isolated SQLite database, and write enabled logs to a discard
sink without skipping encoding. Numbers are medians summarized with
[benchstat](https://pkg.go.dev/golang.org/x/perf/cmd/benchstat).

| Log level and workload | Baseline | Candidate | Latency | Allocated bytes/op |
| --- | ---: | ---: | ---: | ---: |
| Info, catalog with no disabled tools | 3.841 ms | 4.083 ms | No clear change (p=.114) | +7.45% |
| Info, filtered 17-tool catalog | 4.462 ms | 4.003 ms | -10.28% | -12.53% |
| Info, ordinary file stat | 731.2 µs | 688.7 µs | -5.80% | -10.42% |
| Error, catalog with no disabled tools | 3.924 ms | 2.558 ms | -34.81% | -34.48% |
| Error, filtered 17-tool catalog | 4.838 ms | 2.434 ms | -49.69% | -48.35% |
| Error, ordinary file stat | 718.4 µs | 650.8 µs | -9.42% | -17.77% |

The normal Info filtered case used 25.69% fewer allocations. The Info
unfiltered case used fewer allocations but more bytes; profiling associated
the increase with JSON/log encoding rather than more storage reads. No
latency win is claimed for that case. These are local per-operation results,
not production tail latency, upstream provider performance, or peak memory.

To reproduce, place the same `server_contract_e2e_test.go` in both
checkouts, build each with `go test -c ./internal/mcp`, then alternate the
two binaries with `-test.run '^$' -test.bench '^BenchmarkMCPDiscoveryWire$'
-test.benchmem -test.benchtime=140ms`. Compare the results with benchstat.

## Primary references

- [MCP 2026-07-28 release](https://blog.modelcontextprotocol.io/posts/2026-07-28/):
  modern routing, list metadata, and the stateless/legacy distinction.
- [mcp-go v1.8.0 request handling](https://github.com/mark3labs/mcp-go/blob/v1.8.0/server/request_handler.go):
  the typed post-list hook runs before response construction.
- [mcp-go v1.8.0 tool filters](https://github.com/mark3labs/mcp-go/blob/v1.8.0/server/server.go):
  the general filter also checks calls, so it is unsuitable for
  presentation-only preferences.
- [Go benchstat](https://pkg.go.dev/golang.org/x/perf/cmd/benchstat):
  alternate runs and report inconclusive comparisons as inconclusive.
