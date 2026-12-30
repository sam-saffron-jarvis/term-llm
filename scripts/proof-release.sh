#!/usr/bin/env bash
# Run Proof's release-only resource-leak analyzer across root-module packages
# via a temporary modfile, Go overlay, and tool binary.
# Requires built frontend assets (`make frontend` or `make build`).
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

export GOWORK=off
module="miren.dev/proof"
version="v1.0.0"

tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/term-llm-proof-release.XXXXXX")
trap 'rm -rf "$tmpdir"' EXIT

GOBIN="$tmpdir/bin" go install "${module}/cmd/proofvet@${version}"
cp go.mod go.sum "$tmpdir/"
go mod edit -modfile="$tmpdir/go.mod" -require="${module}@${version}"
go mod download -modfile="$tmpdir/go.mod" "$module"
go list -modfile="$tmpdir/go.mod" -f '{{.Dir}}{{"\t"}}{{.Name}}' ./... > "$tmpdir/packages"

python3 - "$tmpdir" "$module" <<'PY'
import json, pathlib, sys

tmpdir = pathlib.Path(sys.argv[1]).resolve()
module = sys.argv[2]
lines = [l for l in (tmpdir / "packages").read_text().splitlines() if l]
if not lines:
    raise SystemExit("proof-release: no packages matched")
replace = {}
for i, line in enumerate(lines):
    dir_path, pkg = line.split("\t", 1)
    src = tmpdir / f"optin_{i}.go"
    src.write_text(f'package {pkg}\n\nimport _ "{module}/constrain"\n')
    virtual = pathlib.Path(dir_path) / "zz_proof_optin.go"
    if virtual.exists():
        raise SystemExit(f"proof-release: file already exists: {virtual}")
    replace[str(virtual)] = str(src)
(tmpdir / "overlay.json").write_text(json.dumps({"Replace": replace}))
PY

go vet -overlay="$tmpdir/overlay.json" -modfile="$tmpdir/go.mod" -vettool="$tmpdir/bin/proofvet" -release ./...
