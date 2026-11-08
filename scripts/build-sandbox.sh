#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"
GO_BIN=${GO_BIN:-go}
DOCKER_BIN=${DOCKER_BIN:-docker}
unset GOROOT
mkdir -p .work/sandbox-image .work/gocache .work/tmp
export GOCACHE="$ROOT/.work/gocache" TMPDIR="$ROOT/.work/tmp"
ARCH=${SANDBOX_ARCH:-$("$GO_BIN" env GOARCH)}
CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" "$GO_BIN" build -o .work/sandbox-image/harness-linux ./cmd/harness
cp sandbox/Dockerfile .work/sandbox-image/Dockerfile
# Only the worker binary and Dockerfile enter the build context; never the repository or credentials.
DOCKER_BUILDKIT=0 "$DOCKER_BIN" build -t localharness-sandbox:dev .work/sandbox-image
