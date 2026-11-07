#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"
mkdir -p .work/gocache .work/tmp outputs
export GOCACHE="$ROOT/.work/gocache" TMPDIR="$ROOT/.work/tmp" PYTHONDONTWRITEBYTECODE=1
GO_BIN=${GO_BIN:-go}
# Do not let a shell-pinned older GOROOT override the selected toolchain.
unset GOROOT
"$GO_BIN" build -o .work/harness ./cmd/harness
# The intermediate binary has compiled successfully; deliver that verified build.
# Rename within this workspace instead of truncating a user's running binary.
cp .work/harness .work/harness-release
mv -f .work/harness-release outputs/harness
printf 'Built: %s/outputs/harness\n' "$ROOT"
