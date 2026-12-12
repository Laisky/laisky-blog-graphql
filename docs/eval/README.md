# MCP Memory Eval Harness Runbook

This is the operator runbook for the pure-Go evaluation harness that produces the
per-plugin scorecards under [./plugin_scorecard.md](plugin_scorecard.md). Use it to run
a scorecard locally, interpret CI output, or capture a new baseline.

## 1. What this is

The Go harness produces a RAG scorecard and per-query JSON using the
[original evaluation design](../proposals/mcp_memory_plugin_manager.md).
The CLI uses a stub plugin and has no live judge or embedding client. Missing
metrics appear as `n/a`. For real storage, indexing and retrieval, follow the
[memory benchmark runbook](memory_benchmark.md).

## 2. Layout

```
internal/mcp/memory/conformance/eval/
  runner.go              # orchestrator; emits scorecard markdown + per-query JSON
  retrieval.go           # Recall@k, nDCG@10, MRR, Hit@5
  ragas.go               # RAGAS v0.4 metric prompts (line-for-line port)
  redteam.go             # OWASP injection + cross-tenant + supersession + GDPR probes
  ops_probe.go           # latency p50/p95/p99, tokens, throughput, cold-vs-warm
  permutation.go         # paired two-sided permutation test (B = 10 000)
  judge_ensemble.go      # multi-judge consensus for FinanceBench answer grading
  scorecard.go           # markdown writer with deterministic key ordering
  testdata/              # golden RAGAS prompts + canned LLM fixtures
cmd/eval-plugin/
  main.go                # scorecard driver with stub storage
tests/eval/golden/       # LFS-tracked golden datasets (see Section 3)
```

## 3. Running locally

The Make targets are the supported entry points; CI uses the same shell-outs.

```bash
# Run the RAG scorecard against tests/eval/golden/.
# Output lands under docs/eval/runs/<sha>/.
make eval-plugin PLUGIN=rag

# Re-capture the frozen Phase-1 baseline (reviewers only — see Section 5).
make eval-baseline-rag
```

Before the first run, pull the LFS-backed golden datasets:

```bash
git lfs pull
```

No API key is needed. Setting `OPENAI_API_KEY` does not activate a judge.

For deterministic local runs that do not need the LLM judge (retrieval-only smoke
checks), the harness's unit tests use an in-memory fake `LLM`; see
`internal/mcp/memory/conformance/eval/*_test.go`.

## 4. Outputs

| Path                                                | Contents                                                                                                                             |
| --------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------ |
| `docs/eval/runs/<sha>/<plugin>_plugin_scorecard.md` | Scorecard for the selected revision.                                                                          |
| `docs/eval/runs/<sha>/raw_per_query.jsonl`          | Per-query metric values backing the scorecard.                                                                     |
| `docs/eval/runs/<sha>/run_metadata.yml`             | Git SHA, run UTC, judge models, hardware spec, Go toolchain, embedding model, golden dataset hashes. Required for replay.            |
| `docs/eval/baseline_v1/rag_plugin_scorecard.md`     | Frozen Phase-1 baseline. Committed once; never overwritten without a baseline reset (Section 5).                                     |
| `docs/eval/baseline_v1/raw_per_query.jsonl`         | Frozen raw metric values backing the baseline. Input to the permutation test when a future plugin is compared against `baseline_v1`. |
| `docs/eval/baseline_v1/run_metadata.yml`            | Git SHA, run UTC, judge models, hardware spec, Go toolchain, embedding model, RAGAS-prompt commit pin. Required for replay.          |

## 5. Baseline workflow

The Phase-1 baseline is captured **once** at the Phase-1 ship and committed in the
same PR as the plugin code. Subsequent runs do not overwrite it. A new baseline is
only adopted on a deliberate scorecard reset, which:

1. Requires a reviewer sign-off (typically the same reviewer pair that signed off on
   the original baseline).
2. Requires a `CHANGELOG.md` entry naming the reset, the reason, and the new run's
   git SHA + UTC.
3. Replaces all three files in `docs/eval/baseline_v1/` atomically. Old baselines are
   not retained in the working tree — git history is the audit trail.

This protocol is documented in [../proposals/mcp_memory_plugin_manager.md#75-gating-thresholds](../proposals/mcp_memory_plugin_manager.md#75-gating-thresholds).

## 6. CI

The [fast-CI policy](../manual/fast_ci.md) keeps evaluation optional.
Manually dispatch `.github/workflows/eval-nightly.yml` to run
`make eval-plugin PLUGIN=rag` and upload scorecards. The workflow has no
nightly schedule, PR trigger or automatic PR comments.

## 7. Adding a plugin

A future plugin needs an explicit construction path in `cmd/eval-plugin/main.go`
and a corresponding update to the manual workflow. The harness uses the
`plugin.Plugin` interface. Store deterministic fixtures under
`internal/mcp/memory/conformance/eval/testdata/`.

## 7.1 Historical PageIndex scores

PageIndex is retired and no longer runnable. Earlier measurements are archived
in the [baseline directory](baselines/local/pageindex/); new runs use RAG only.

## 8. References

- Eval harness design — [../proposals/mcp_memory_plugin_manager.md#46-eval-harness-assets-and-baseline_v1-deliverables](../proposals/mcp_memory_plugin_manager.md#46-eval-harness-assets-and-baseline_v1-deliverables)
- Quantitative framework — [../proposals/mcp_memory_plugin_manager.md#7-quantitative-evaluation-framework-2026-industrial-standard](../proposals/mcp_memory_plugin_manager.md#7-quantitative-evaluation-framework-2026-industrial-standard)
- Plugin index — [./plugin_scorecard.md](plugin_scorecard.md)
- Operator manual — [../manual/mcp_memory_plugins.md](../manual/mcp_memory_plugins.md)
