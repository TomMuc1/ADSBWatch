#!/bin/sh
# Opens ADSBWatch in the browser of this computer (menu entry), with the port of the settings.
#   open_page.sh <config.json> [port]   with "port" it only prints that
port="$(tr -d '\r\n' < "$1" 2>/dev/null | sed -nE 's/.*"web"[[:space:]]*:[[:space:]]*\{[^{}]*"port"[[:space:]]*:[[:space:]]*([0-9]+).*/\1/p')"
# One that is not possible is replaced, as the service does.
if ! { [ "${port:-0}" -ge 1024 ] && [ "$port" -le 65535 ]; } 2>/dev/null; then port=8090; fi
if [ "${2:-}" = port ]; then echo "$port"; else exec xdg-open "http://localhost:$port"; fi
