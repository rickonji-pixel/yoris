#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"
unset GOROOT
GO_BIN=${GO_BIN:-go}
mkdir -p .work/gocache .work/tmp
export GOCACHE="$ROOT/.work/gocache" TMPDIR="$ROOT/.work/tmp" HARNESS_SANDBOX_TEST=1
"$GO_BIN" test -race -v ./internal/harness ./internal/sandbox -run 'TestSandboxActual|TestPermissionSchema' -count=1
