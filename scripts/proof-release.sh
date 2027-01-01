#!/usr/bin/env bash
# Run Proof's release check in the root and nested modules without adding a dependency.
# Requires built frontend assets (`make frontend` or `make build`).
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
export GOWORK=off

tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/term-llm-proof-release.XXXXXX")
trap 'rm -rf "$tmpdir"' EXIT
bin=$(cd "$tmpdir" && pwd)
GOBIN="$bin" go install miren.dev/proof/cmd/proofvet@v1.2.0

# ./... stops at each nested go.mod. Match the module's declared import path.
# It also picks up Go files in the repository's gitignored tmp/, so drop those.
for dir in . internal/reflow internal/terminal/renderer internal/terminal/runtime; do
  echo "==> $dir: Proof release check"
  (
    cd "$dir"
    module=$(go list -m)
    packages=$(go list -e ./... | grep -Ev "^${module}/tmp(/|\$)")
    # shellcheck disable=SC2086 # One import path per word.
    go vet -vettool="$bin/proofvet" -release -checked="${module}/..." $packages
  )
done
