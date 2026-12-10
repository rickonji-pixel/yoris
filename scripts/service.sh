#!/bin/sh
set -eu
LABEL=com.localharness.manus3
DOMAIN="gui/$(id -u)"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
case "${1:-status}" in
  start) launchctl bootstrap "$DOMAIN" "$PLIST" ;;
  stop) launchctl bootout "$DOMAIN/$LABEL" ;;
  restart)
    if launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1; then
      launchctl bootout "$DOMAIN/$LABEL"
      sleep 1
    fi
    launchctl bootstrap "$DOMAIN" "$PLIST"
    ;;
  status) launchctl print "$DOMAIN/$LABEL" ;;
  *) printf 'Usage: sh scripts/service.sh start|stop|restart|status\n' >&2; exit 1 ;;
esac
