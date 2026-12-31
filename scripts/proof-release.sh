#!/usr/bin/env bash
# Run Proof's release-only resource-leak analyzer across root-module packages
# via a temporary proofvet binary (no go.mod, go.sum, or Go source edits).
# Requires built frontend assets (`make frontend` or `make build`).
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

export GOWORK=off

mod_path=$(go list -m)
if [[ -z "$mod_path" ]]; then
  echo "proof-release: failed to resolve module path" >&2
  exit 1
fi

tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/term-llm-proof-release.XXXXXX")
trap 'rm -rf "$tmpdir"' EXIT

GOBIN="$tmpdir" go install miren.dev/proof/cmd/proofvet@v1.1.0
go vet -vettool="$tmpdir/proofvet" -release -checked="${mod_path}/..." ./...
