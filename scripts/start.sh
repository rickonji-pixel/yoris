#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
# Machine-specific paths live outside the workspace, never in version control.
LOCAL_CONFIG=${HARNESS_LOCAL_CONFIG:-"$HOME/Library/Application Support/LocalHarness/manus-3/local.env"}
if [ -f "$LOCAL_CONFIG" ]; then
  set -a
  . "$LOCAL_CONFIG"
  set +a
fi
if [ -x /opt/homebrew/bin/docker ]; then
  PATH="/opt/homebrew/bin:$PATH"
  export PATH
fi
if [ "${HARNESS_DOCKER_PROVIDER:-}" = colima ]; then
  PROFILE=${HARNESS_COLIMA_PROFILE:-harness-sandbox}
  if ! colima status --profile "$PROFILE" >/dev/null 2>&1; then
    colima start --profile "$PROFILE" --activate=false --ssh-config=false
  fi
fi
if ! docker info >/dev/null 2>&1; then
  printf 'Docker engine unavailable; check the configured local runtime.\n' >&2
  exit 1
fi
# This machine's optional DNS adapter must follow Colima's Docker provisioning.
if [ "${HARNESS_DOCKER_PROVIDER:-}" = colima ] && [ -n "${HARNESS_COLIMA_DNS_SERVICE:-}" ]; then
  colima ssh --profile "$PROFILE" -- sudo systemctl restart "$HARNESS_COLIMA_DNS_SERVICE"
fi
if ! docker image inspect "${HARNESS_SANDBOX_IMAGE:-localharness-sandbox:dev}" >/dev/null 2>&1; then
  printf 'Sandbox image missing; run scripts/build-sandbox.sh.\n' >&2
  exit 1
fi
export HARNESS_WEB_MODE=start
exec sh "$ROOT/scripts/web.sh" \
  --addr "${HARNESS_APP_ADDR:-127.0.0.1:8765}" \
  --sandbox-cpus "${HARNESS_SANDBOX_CPUS:-4}" \
  --sandbox-memory "${HARNESS_SANDBOX_MEMORY:-4g}" \
  --sandbox-image "${HARNESS_SANDBOX_IMAGE:-localharness-sandbox:dev}" "$@"
