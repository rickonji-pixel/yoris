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
cp .work/harness .work/yoris-release
mv -f .work/yoris-release outputs/yoris
# Existing launchers and packages use outputs/harness; copy rather than hardlink
# so sandbox workspace mount checks never reject nlink > 1 inside this repo.
cp outputs/yoris .work/harness-compat
mv -f .work/harness-compat outputs/harness
printf 'Built: %s/outputs/yoris\n' "$ROOT"
