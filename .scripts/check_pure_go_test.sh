#!/usr/bin/env bash
# Run locally with bash .scripts/check_pure_go_test.sh.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fixture="$(mktemp -d)"
trap 'rm -rf "$fixture"' EXIT
mkdir "$fixture/.scripts"
cp "$root/.scripts/check_pure_go.sh" "$fixture/.scripts/"
cd "$fixture"

# Failed inspection must be distinguishable from a clean search.
if .scripts/check_pure_go.sh 2>/dev/null; then
    echo 'Guard accepted a failed Git search.' >&2
    exit 1
fi
git init -q
echo 'package fixture' > fixture.go
git add fixture.go
.scripts/check_pure_go.sh
echo 'import _ "github.com/Laisky/laisky-blog-graphql/internal/mcp/memory/plugins/pageindex"' >> fixture.go
if .scripts/check_pure_go.sh 2>/dev/null; then
    echo 'Guard accepted a retired import.' >&2
    exit 1
fi
git restore --worktree fixture.go
mkdir -p internal/mcp/memory/plugins/pageindex
if .scripts/check_pure_go.sh 2>/dev/null; then
    echo 'Guard accepted a restored engine.' >&2
    exit 1
fi
