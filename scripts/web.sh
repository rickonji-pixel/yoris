#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"
# Use an existing environment first; never print or copy the private configuration.
if [ -z "${OPENROUTER_API_KEY:-}" ] && [ -f "$ROOT/../.secrets/openrouter.env" ]; then
  set -a
  . "$ROOT/../.secrets/openrouter.env"
  set +a
fi
if [ -z "${REVIEWER_API_KEY:-}" ] && [ -f "$ROOT/.secrets/reviewer.env" ]; then
  set -a
  . "$ROOT/.secrets/reviewer.env"
  set +a
fi
if [ ! -x "$ROOT/outputs/harness" ]; then sh "$ROOT/scripts/build.sh"; fi
exec "$ROOT/outputs/harness" serve "$@"
