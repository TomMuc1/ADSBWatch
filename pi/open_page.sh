#!/bin/sh
# Opens ADSBWatch in the browser of this computer (menu entry), with the port of the settings.
#   open_page.sh <config.json> [port]   with "port" it only prints that
port="$(tr -d '\r\n' < "$1" 2>/dev/null | sed -nE 's/.*"web"[[:space:]]*:[[:space:]]*\{[^{}]*"port"[[:space:]]*:[[:space:]]*([0-9]+).*/\1/p')"
port="${port:-8090}"
if [ "${2:-}" = port ]; then echo "$port"; else exec xdg-open "http://localhost:$port"; fi
