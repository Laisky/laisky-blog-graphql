# MCP Memory Plugins Operator Manual

This manual is for operators running the MCP server and routing memory traffic between
backends. It covers configuration, routing rules, capability vectors, bring-up procedures,
telemetry, and troubleshooting for the plugin manager that fronts the `file_*` toolset.

## 1. Overview

The `file_*` tools (`file_stat`, `file_read`, `file_write`, `file_delete`, `file_rename`,
`file_list`, `file_search`) are served through a plugin manager. The manager owns one or
more registered backends, each implementing a uniform `Plugin` interface, and resolves a
plugin per call from two inputs: an optional `plugin` field on the tool input and a single
global `default_plugin` setting. The public tool schemas are unchanged apart from that one
additive optional field.

Plugins shipped today:

| Plugin      | Status                                | Engine                                                                       |
| ----------- | ------------------------------------- | ---------------------------------------------------------------------------- |
| `rag`       | Shipping; default and only supported  | Existing Postgres + pgvector + BM25 + optional rerank stack                  |
| `pageindex` | Disabled (maintainer decision, 2026-11-27) | Retired; the implementation and offline evaluator have been removed |

RAG is the default and only supported memory backend. See [Section 6](#6-pageindex-retirement)
for what a stale PageIndex configuration or an explicit `plugin="pageindex"` does.

Background and the full design rationale live in
[../proposals/mcp_memory_plugin_manager.md](../proposals/mcp_memory_plugin_manager.md).

## 2. Configuration

The plugin manager reads `settings.mcp.tools.memory.*`.

```yaml
settings:
  mcp:
    memory:
      default_plugin: 'rag' # the only supported value; a stale "pageindex" resolves to "rag"
      plugins:
        rag: {} # all current settings.mcp.files.* re-rooted under here
        # pageindex: ignored by the API server (Section 6)
```

`settings.mcp.tools.memory.plugins.rag.*` carries the keys that previously lived under
`settings.mcp.files.*` (chunking, embedder, BM25, rerank, async indexing, version
retention). Field semantics are unchanged; only the YAML location moved.

### 2.1 Legacy configuration shim

Operators running pre-refactor configs can keep using `settings.mcp.files.*`. At config
load time the server translates any legacy keys into `settings.mcp.tools.memory.plugins.rag.*`
and emits exactly **one** WARN line per process announcing the deprecation. The shim is
**removed in the next minor release after Phase 3**. Migrate at your earliest convenience
by moving the keys to their new location; equivalent settings produce identical observable
behavior (acceptance A5 in the proposal).

If you set both the legacy and the new key for the same logical setting, the new key
wins. The shim only fills holes; it never overrides.

## 3. Routing rules

Resolution order (first match wins):

1. **Per-call argument** — every memory-surface tool gains an optional `plugin` field.
2. **Default** — `settings.mcp.tools.memory.default_plugin`, fallback `"rag"`.

There is no per-project, per-API-key, or per-tenant override map. If a class of project
needs a non-default plugin, teach the agent to pass `plugin=<name>` for those projects.
If everyone needs to move, flip `default_plugin`.

### 3.1 The `plugin` argument

```json
{
  "plugin": {
    "type": "string",
    "enum": ["rag", "pageindex", "auto"],
    "default": "auto",
    "description": "Memory backend to handle this call. 'auto' uses settings; explicit values pin this single call."
  }
}
```

| Value         | Meaning                                                                                                                |
| ------------- | ---------------------------------------------------------------------------------------------------------------------- |
| omitted       | Identical to `"auto"`.                                                                                                 |
| `"auto"`      | Resolve via `default_plugin`.                                                                                          |
| `"rag"`       | Pin this single invocation to `rag_plugin`.                                                                            |
| `"pageindex"` | Disabled. `INVALID_ARGUMENT` with `pageindex plugin is disabled; rag is the supported memory backend` and `available_plugins` (e.g. `["rag"]`). |
| unknown name  | `INVALID_ARGUMENT`; response includes `available_plugins=[...]` in `structuredContent` so the caller can self-correct. |

The `pageindex` value stays in the MCP `plugin` enum (and in the GraphQL `MemoryPlugin`
enum as `PAGEINDEX`) for wire compatibility only. The same applies to the `plugin`
argument of the `memory_*` tools.

### 3.2 Cross-plugin reads

A path written under plugin A is **not** silently visible to a read pinned to plugin B.
If a `file_read` / `file_stat` / `file_list` / `file_search` is pinned to plugin B and
the path does not exist there, the response is `NOT_FOUND` with a hint of the form
`"path exists under plugin=A; pass plugin=A to read it"`. The manager never falls back
across plugins; doing so would defeat tenant isolation between engines and surprise the
caller.

Mutations are sticky: a `file_write` under plugin X stores the path under X only. There
is no implicit migration on write or read.

### 3.3 File-level summaries in search results

Regardless of the resolved plugin, every `file_search` hit returns a `file_summary`: a
concise, English, file-level overview (≤ 300 words / 2,048 bytes) bound to the same
content generation as the matched chunk. `rag` publishes it through its asynchronous
index worker (a just-written file may briefly return without one; a slow or missing
summarizer yields a bounded deterministic fallback, never an empty field). PageIndex is
disabled, so the live server runs no PageIndex summary producer. The summary is display-only response
metadata and never changes ranking, and it is redacted from logs and call audits. See
[`docs/proposals/file_search_file_summaries.md`](../proposals/file_search_file_summaries.md)
for configuration (`...plugins.rag.index.file_summary.*`), readiness, and rollback.

## 4. Capabilities

Each plugin advertises a capability vector consumed by error hints and operator dashboards.
The schema is unchanged across plugins — only the values differ.

| Field              | `rag` value                                                  |
| ------------------ | ------------------------------------------------------------ |
| `SearchModes`      | `["hybrid", "semantic", "lexical"]`                          |
| `SupportsRandomIO` | `true`                                                       |
| `SupportsRename`   | `true`                                                       |
| `SupportsVersions` | `true` (rows in `mcp_file_versions`)                         |
| `MaxPayloadBytes`  | inherited from the existing `mcp_files` payload limits       |
| `AsyncIndexing`    | `true`                                                       |
| `FreshnessWindow`  | `5s` (search visibility lag after a successful `file_write`) |
| `Notes`            | "Hybrid pgvector + BM25 + optional rerank"                   |

The freshness window is part of the user contract documented for the conformance suite
row C05/R06 in [the proposal §5.1 / §5.2](../proposals/mcp_memory_plugin_manager.md#51-conformance-suite--user-observable-scenarios).

## 5. Operating procedures

### 5.1 Bring-up checklist

1. Confirm `settings.mcp.tools.memory.default_plugin` is set (defaults to `"rag"` if absent).
2. Confirm legacy `settings.mcp.files.*` keys are either migrated or relied on intentionally
   (a single startup WARN means the shim is active).
3. Restart the MCP server. The manager constructs `rag_plugin` and starts it; failure to
   build any registered plugin aborts startup with a wrapped error naming the plugin.
4. Hit `tools/list` from a known-good MCP client. Every `file_*` tool must show one new
   optional `plugin` field; everything else byte-identical to the prior schema.
5. Run a write/list/stat/search/read/delete script under the default plugin; expect the
   pre-refactor behavior unchanged (acceptance A1).

### 5.2 Switching the default

1. Update `settings.mcp.tools.memory.default_plugin` to the new plugin name. Only `"rag"` is
   supported. A stale `"pageindex"` passes config validation and does not fail startup: the
   default resolves to `rag` and the server logs one startup WARN.
2. Restart the server. The change is config-reload, no migration required.
3. Replay the smoke script. Use RAG for all FileIO access: an explicit `plugin=pageindex`
   is rejected with `INVALID_ARGUMENT`. Files PageIndex wrote earlier are readable through
   RAG but have no RAG search chunks until they are written again
   ([Section 6.3](#63-system-namespace)).

### 5.3 Verifying routing

Every tool invocation logs the resolved plugin name on its request log entry. Per-plugin
call volumes are observable via the metric prefix `mcp.memory.<plugin>.*`
([Section 8](#8-telemetry)).

The reference acceptance set for "working" lives at
[../proposals/mcp_memory_plugin_manager.md#6-acceptance-criteria](../proposals/mcp_memory_plugin_manager.md#6-acceptance-criteria).
A1, A2, A3, A5, A9 cover Phase 1; the remainder track Phases 2–4.

## 6. PageIndex retirement

PageIndex was disabled on November 27, 2026 and its implementation has now
been removed, including offline indexing and benchmarks. RAG is the only
supported engine. Archived benchmark scores remain historical evidence.

### 6.1 Stale configuration

- A `settings.mcp.tools.memory.plugins.pageindex.*` block, including `llm.api_key`, is
  ignored. The server logs one startup WARN and never logs the key. Remove the block.
- `default_plugin: pageindex` passes config validation and does not fail startup. The
  default resolves to `rag` and the server logs one startup WARN. Set
  `default_plugin: rag` to clear it.
- An explicit `plugin="pageindex"` on a `file_*` or `memory_*` tool, or
  `MemoryPlugin.PAGEINDEX` in GraphQL, returns `INVALID_ARGUMENT` with the message
  `pageindex plugin is disabled; rag is the supported memory backend` and the
  `available_plugins` extra (e.g. `["rag"]`). Drop the argument or pass `rag`.

### 6.2 FileIO does not depend on a search index

FileIO writes, deletes and renames, including cross-project moves (`file_rename` with
`target_project`), never depend on a search index. They do no PageIndex catalog, tree,
model or state work, and no system-state hook runs in their transaction. A rename that
the path rules allow is never refused for indexing reasons, including extension changes
such as `.txt -> .md`, `.md -> .pdf` and `.md -> .txt`. RAG keeps its index-job (outbox)
behavior.

### 6.3 System namespace

Earlier releases stored PageIndex tree JSON and its catalog in `mcp_files` rows owned by
the system namespace under `system_owner='pageindex'`. These rows are left in place.
The retirement applies no schema changes or cleanup. The historical startup
migration and the system-owner SQL predicates are unchanged; user-facing
requests still cannot see these rows.

User files that PageIndex wrote in earlier releases keep `skip_rag_index`, so RAG holds
no chunks for them until they are written again through RAG.

## 6.7 Phase 3: Shadow replay (removed)

Shadow replay is removed. RAG and PageIndex use the same FileIO service, so replaying a
mutation through a second plugin changed the same file twice; there is no requirement
for it, so it is not repaired or replaced (proposal §7.8). Each `file_write`,
`file_delete` and `file_rename` runs once, on the plugin selected by the optional
`plugin` field or `settings.mcp.tools.memory.default_plugin` (default `rag`). The
`cmd/promote-pageindex` analyzer is removed with it; measure RAG offline with the
eval harness (Section 7).

Remove any `settings.mcp.tools.memory.shadow.*` block from the configuration. The keys
are ignored and do not fail startup; `enabled: true` logs one startup warning,
`memory plugin shadow replay was removed; the setting is ignored`.

## 7. Eval harness

Plugin quality is tracked by a pure-Go scorecard harness under
`internal/mcp/memory/conformance/eval/`. Operators rarely run it locally; CI runs it
nightly per plugin and on every PR that touches plugin code. The runbook lives at
[../eval/README.md](../eval/README.md).

Two top-level Make targets:

```bash
# Run the §7.3 suite for a plugin against the per-PR run directory.
make eval-plugin PLUGIN=rag

# Re-capture the frozen Phase-1 baseline. Reviewers only.
make eval-baseline-rag
```

The frozen Phase-1 baseline lives at
[../eval/baseline_v1/rag_plugin_scorecard.md](../eval/baseline_v1/rag_plugin_scorecard.md).
It is committed once and **never overwritten** without a `CHANGELOG.md` entry and a
documented baseline reset (proposal §7.5).

The plugin index page at [../eval/plugin_scorecard.md](../eval/plugin_scorecard.md) lists
every plugin's latest scorecard.

## 8. Telemetry

### 8.1 Metric prefix

Per-plugin metrics carry the prefix `mcp.memory.<plugin>.*`. The exact label set is owned
by the metric registry, but the prefix is stable. Use it to attribute load and latency
to the right plugin in dashboards.

### 8.2 Per-call billing metadata

RAG does not emit PageIndex's former per-call LLM counters. Embedding cost
continues to be reported through the existing embedder telemetry and attributed
to the user's own credentials.

## 9. Troubleshooting

| Symptom                                                                                   | Likely cause                                                                                                     | Action                                                                                            |
| ----------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------- |
| Tool returns `INVALID_ARGUMENT` with `available_plugins=[...]`                            | Caller passed an unknown plugin name (typo, version mismatch, future plugin not yet shipped).                    | Pass one of the listed names, or omit the field to use `default_plugin`.                          |
| Tool returns `NOT_FOUND` with hint "path exists under plugin=A; pass plugin=A to read it" | Path was written via plugin A and the current call is pinned to plugin B (or vice versa).                        | Re-issue the call with `plugin=A`. The manager does not silently cross plugins by design.         |
| Tool returns `INVALID_ARGUMENT` "pageindex plugin is disabled; rag is the supported memory backend" | The caller selected `pageindex` (`plugin="pageindex"`, or `MemoryPlugin.PAGEINDEX` in GraphQL). PageIndex is disabled; no configuration enables it. | Drop the `plugin` field or pass one of `available_plugins` (e.g. `rag`). See Section 6.1. |
| Startup WARN about a PageIndex block or `default_plugin: pageindex` | Stale configuration. The block is ignored and the default resolves to `rag`. | Remove the `pageindex` block and set `default_plugin: rag`. |
| Single startup WARN about deprecated `settings.mcp.files.*`                               | Legacy-config shim translated old keys.                                                                          | Move keys to `settings.mcp.tools.memory.plugins.rag.*` before the shim is removed (post-Phase 3). |
| Single startup WARN `memory plugin shadow replay was removed; the setting is ignored`     | `settings.mcp.tools.memory.shadow.enabled` is still `true`; shadow replay was removed (Section 6.7).             | Delete the `settings.mcp.tools.memory.shadow.*` block. Nothing is replayed either way.            |
| Two routing layers seem active                                                            | There is no second layer. The only inputs are the per-call `plugin` argument and `default_plugin`.               | Confirm by reading the request log entry's resolved-plugin field.                                 |

## 10. References

- Design proposal — [../proposals/mcp_memory_plugin_manager.md](../proposals/mcp_memory_plugin_manager.md)
- Architecture overview — [../arch/mcp_memory.md](../arch/mcp_memory.md)
- File-tool manual — [mcp_files.md](mcp_files.md)
- Memory tool manual — [mcp_memory.md](mcp_memory.md)
- Eval runbook — [../eval/README.md](../eval/README.md)
- Plugin requirements — [../requirements/mcp_memory_plugins.md](../requirements/mcp_memory_plugins.md)
