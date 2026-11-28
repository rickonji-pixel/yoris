#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"
# Keep an explicit config path stable for children that run in a different directory.
if [ -z "${HARNESS_CONFIG:-}" ] && [ -f "$ROOT/config/service.local.json" ]; then
  export HARNESS_CONFIG="$ROOT/config/service.local.json"
fi
if [ ! -x "$ROOT/outputs/harness" ]; then sh "$ROOT/scripts/build.sh"; fi
MODE=${HARNESS_WEB_MODE:-serve}
case "$MODE" in serve|start) ;; *) printf 'HARNESS_WEB_MODE must be serve or start\n' >&2; exit 1 ;; esac
exec "$ROOT/outputs/harness" "$MODE" "$@"
