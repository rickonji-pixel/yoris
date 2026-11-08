#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"
mkdir -p .work/gocache .work/tmp
# Deterministic tests must never load real model/COS credentials.
printf '{}' > .work/test-service.json
export HARNESS_CONFIG="$ROOT/.work/test-service.json"
export GOCACHE="$ROOT/.work/gocache" TMPDIR="$ROOT/.work/tmp" PYTHONDONTWRITEBYTECODE=1
GO_BIN=${GO_BIN:-go}
# Do not let a shell-pinned older GOROOT override the selected toolchain.
unset GOROOT
"$GO_BIN" test -race -v ./... > .work/go-tests.txt 2>&1
cat .work/go-tests.txt
"$GO_BIN" vet ./...
python3 -m unittest discover -s plugins -p 'test_plugins.py' -v > .work/plugin-tests.txt 2>&1
cat .work/plugin-tests.txt
python3 -m unittest discover -s tests -p 'test_files.py' -v > .work/files-tests.txt 2>&1
cat .work/files-tests.txt
GO_BIN="$GO_BIN" sh scripts/build.sh
node --check internal/webapp/static/app.js
node tests/stream_ui.test.cjs
python3 scripts/smoke.py
python3 scripts/executor_smoke.py
printf '\nPASS: host tests, plugin tests, vet, real CLI integration.\nNo LLM calls were made; live Agent checks are separate.\n'
