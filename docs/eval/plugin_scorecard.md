# MCP Memory Plugin Scorecards

The [RAG scorecard](baseline_v1/rag_plugin_scorecard.md) is the frozen
Phase 1 baseline. To generate a scorecard locally, run `make eval-plugin PLUGIN=rag`.
The manual workflow uploads results as artifacts. Updating the frozen baseline
requires a documented reset.

The [old PageIndex scorecard](baseline_v1/pageindex_plugin_scorecard.md) is a
historical placeholder. The [archived local measurements](baselines/local/pageindex/)
record earlier runs. PageIndex can no longer be evaluated on this branch.

For the harness runbook (running locally, capturing a new baseline, interpreting CI
output) see [./README.md](./README.md).
