#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"
mkdir -p .work/home .work/gocache .work/gopath .work/tmp outputs
export HOME="$ROOT/.work/home" GOCACHE="$ROOT/.work/gocache" GOPATH="$ROOT/.work/gopath" TMPDIR="$ROOT/.work/tmp" GOTOOLCHAIN=local
go build -o .work/harness ./cmd/harness
# The intermediate binary has compiled successfully; deliver that verified build.
# Rename within this workspace instead of truncating a user's running binary.
cp .work/harness .work/harness-release
mv -f .work/harness-release outputs/harness
printf 'Built: %s/outputs/harness\n' "$ROOT"
