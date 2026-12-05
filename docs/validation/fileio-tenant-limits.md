# FileIO tenant limits validation

Measured on an isolated, quiet PostgreSQL 17.12 cluster with the pgvector
extension, Go 1.27.4, and local loopback MCP. Baseline is the reviewed atomic
implementation at `3f3511bb` with the same master merge resolution; candidate
adds tenant quotas and bounded atomic state and work. For each case the table
shows the median of three runs of 12 ordinary operations with 128-byte text.
The SDK case sends a complete `AfterTurn` over MCP, with prior turns retained
as the session grows.

| Operation | Before ms/op | After ms/op | Before WAL bytes/op | After WAL bytes/op |
| --- | ---: | ---: | ---: | ---: |
| Replace an existing file | 1.391 | 1.389 | 1,653 | 1,709 |
| Delete a file | 1.101 | 1.158 | 3,673 | 3,791 |
| Rename a file | 1.674 | 1.733 | 2,296 | 2,360 |
| SDK memory turn | 16.774 | 17.479 | 32,372 | 33,209 |

The delete WAL column also includes the insert used to recreate the test file
outside the timed section. WAL is sampled across the disposable cluster, not
attributed to individual SQL statements. These small runs are a sanity check,
not production latency or contention measurements; lock duration was not
instrumented. The active quota aggregate is scoped by authenticated tenant; the existing tenant-leading active-file index
is available to PostgreSQL. Plans at production cardinality were not measured. Ordinary non-growing
writes, deletes, and renames do not need to scan tenant usage; a required/optional
atomic phase takes at most one before/after aggregate pair rather than
aggregating after every mutation. Snapshot and receipt acceptance uses bounded
metadata independent of the ordinary active-file quota.

Re-run using a disposable PostgreSQL DSN with pgvector available:

```sh
go test ./internal/mcp -run '^$' -bench BenchmarkFileIOPostgres -benchtime=12x -count=3
go test -race -p 1 ./internal/mcp/files ./internal/mcp/memory ./internal/mcp/tools ./internal/mcp
```

Set `FILEIO_TEST_POSTGRES_DSN` for both commands (`MCP_FILES_TEST_POSTGRES_DSN`
for PostgreSQL-specific mutation-lock fixtures as well). Keep execution serial
across packages because PostgreSQL tenant advisory keys are database-wide.

## Receipt and test-fixture review follow-up

- The same tenant-scoped receipt admission check covers applied batches and
  successful guards that skip file work. Exact retained receipts replay before
  admission; explicitly empty snapshot checks still publish nothing.
- Admission can reclaim one bounded page of expired legacy receipts and count
  only the live rows, up to the cap, when expired backlog remains.
- On PostgreSQL 17.12, two concurrent initializations of a fresh pgvector
  extension reproduced a collision on `pg_extension_name_index`. Both passed
  after the extension was installed once. The dispatch workflow now installs
  it before Go starts its parallel package tests.
- The old public SDK benchmark exhausted its 64 KiB tenant fixture in a
  requested 400-iteration run. With a fresh tenant every eight turns, the same
  benchmark completed 1,000 iterations without changing the quota. Tenant
  fixture construction is outside the timer. This long run validates
  isolation, not a speedup over the original 12-operation measurements;
  the session-length distributions differ.
