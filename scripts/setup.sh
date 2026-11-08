#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"
sh scripts/build.sh
for plugin in workspace reports; do
  if ! ./outputs/harness show "$plugin" >/dev/null 2>&1; then
    ./outputs/harness install "./plugins/$plugin" --trust
  fi
  ./outputs/harness enable "$plugin"
done
./outputs/harness list
printf '\nReady. Load HARNESS_MODEL_API_KEY, then use outputs/harness run.\nOnly the two bundled, reviewed plugins were installed; no model call was made.\n'
