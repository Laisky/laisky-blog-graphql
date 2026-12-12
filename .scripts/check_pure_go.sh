#!/usr/bin/env bash
# The legacy selector and database migration remain for compatibility, but
# no application, benchmark or evaluation may depend on the retired engine.
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ -e internal/mcp/memory/plugins/pageindex ]] ||
    git grep -qF 'internal/mcp/memory/plugins/pageindex"' -- '*.go'; then
    echo "Retired PageIndex engine must not be built or imported." >&2
    exit 1
fi
