#!/bin/sh
# Usage: check-minos.sh <max-macos-version> <binary>...
# Fails if a Mach-O binary requires a newer macOS than allowed (SPEC section 1).
set -eu
max="$1"; shift
rc=0
for bin in "$@"; do
  min=$(otool -l "$bin" | awk '
    /LC_BUILD_VERSION/ {b=1}
    b && $1=="minos" {print $2; exit}
    /LC_VERSION_MIN_MACOSX/ {v=1}
    v && $1=="version" {print $2; exit}')
  if [ -z "$min" ]; then echo "ERROR: no minos found in $bin"; rc=1; continue; fi
  # compare dotted versions
  if [ "$(printf '%s\n%s\n' "$min" "$max" | sort -V | tail -1)" != "$max" ]; then
    echo "ERROR: $bin requires macOS $min (allowed: <= $max)"; rc=1
  else
    echo "OK: $bin minos $min <= $max"
  fi
done
exit $rc
