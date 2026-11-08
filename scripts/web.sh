#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"
# One explicit service configuration for main/review/recovery models and COS.
export HARNESS_CONFIG="${HARNESS_CONFIG:-$ROOT/config/service.local.json}"
if [ ! -x "$ROOT/outputs/harness" ]; then sh "$ROOT/scripts/build.sh"; fi
MODE=${HARNESS_WEB_MODE:-serve}
case "$MODE" in serve|start) ;; *) printf 'HARNESS_WEB_MODE must be serve or start\n' >&2; exit 1 ;; esac
exec "$ROOT/outputs/harness" "$MODE" "$@"
