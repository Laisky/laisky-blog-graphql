#!/usr/bin/env bash
# Reject the retired engine while allowing its legacy wire selector.
set -euo pipefail
cd "$(dirname "$0")/.."
engine=internal/mcp/memory/plugins/pageindex
if [[ -e "$engine" ]]; then
    echo "Retired PageIndex engine must not be restored." >&2
    exit 1
fi
if git grep -qF "$engine\"" -- '*.go'; then
    echo "Retired PageIndex engine must not be imported." >&2
    exit 1
else
    status=$?
    # Only a completed search with no matches is clean.
    if (( status != 1 )); then exit "$status"; fi
fi
