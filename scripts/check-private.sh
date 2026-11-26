#!/bin/bash
# Search a source tree for private data before it gets published.
# Usage: check-private.sh [dir]   (default: .)
# Patterns come from .private-patterns in the project root (one regex per line, not in git).
set -euo pipefail
PATTERNS="$(cd "$(dirname "$0")/.." && pwd)/.private-patterns"
DIR="${1:-.}"
if [ ! -f "$PATTERNS" ]; then
	echo "error: $PATTERNS not found. Create it with one regex per line (do not commit it)." >&2
	exit 2
fi
[ -d "$DIR" ] || { echo "error: no such directory: $DIR" >&2; exit 2; }
# Comments and empty lines are dropped: an empty pattern would match everything.
ACTIVE="$(mktemp)"
trap 'rm -f "$ACTIVE"' EXIT
grep -vE '^[[:space:]]*(#|$)' "$PATTERNS" > "$ACTIVE" || { echo "error: $PATTERNS has no patterns" >&2; exit 2; }
cd "$DIR"
# Skipped: files that are never published (see the allow list of the public repo) and local-only files.
# grep exits 1 without matches (xargs then reports non-zero), so decide by the output.
hits="$(find . \( -path ./.git -o -path ./.toolchain -o -path ./dist -o -path ./build -o -path ./erledigt \
	-o -path ./uebergabe -o -path ./.claude \) -prune -o -type f \
	! -path ./SPEC.md ! -path ./FORTSCHRITT.md ! -path ./CLAUDE.md ! -path './PLAN-*.md' \
	! -path ./.private-patterns ! -path './testdata/real-*.ndjson' ! -name .DS_Store -print0 |
	xargs -0 grep -nHIiE -f "$ACTIVE" -- || true)"
if [ -n "$hits" ]; then
	printf '%s\n' "$hits" | cut -c1-200
	echo "check-private: private data found in $(printf '%s\n' "$hits" | cut -d: -f1 | sort -u | wc -l | tr -d ' ') file(s)" >&2
	exit 1
fi
echo "check-private: OK, no hits in $DIR"
