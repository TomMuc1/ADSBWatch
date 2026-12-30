#!/bin/bash
# Search a source tree for private data before it gets published.
# Usage: check_private.sh [dir]   (default: .)
# Patterns come from privat/private_patterns in the project root (one regex per line; privat/ is never in git).
# File names, text files, binary files, and what can be read in pictures and PDF (text_of.swift; recognizing text
# in pictures can miss some, so look at new ones yourself). All files are checked, including working notes: private
# data belongs only in privat/.
set -euo pipefail
TOOLS="$(cd "$(dirname "$0")" && pwd)"
PATTERNS="$TOOLS/../privat/private_patterns"
DIR="${1:-.}"
if [ ! -f "$PATTERNS" ]; then
	echo "error: $PATTERNS not found. Create it with one regex per line (do not commit it)." >&2
	exit 2
fi
[ -d "$DIR" ] || { echo "error: no such directory: $DIR" >&2; exit 2; }
# Comments and empty lines are dropped: an empty pattern would match everything.
ACTIVE="$(mktemp)"
LIST="$(mktemp)"
trap 'rm -f "$ACTIVE" "$LIST"' EXIT
grep -vE '^[[:space:]]*(#|$)' "$PATTERNS" > "$ACTIVE" || { echo "error: $PATTERNS has no patterns" >&2; exit 2; }
cd "$DIR"
# Skipped: git data, toolchain, build output and local-only files.
find . \( -path ./.git -o -path ./.toolchain -o -path ./dist -o -path ./build -o -path ./privat -o -path ./public \
	-o -path ./.claude -o -path './testdata/worstcase_*' \) -prune -o -type f ! -name .DS_Store -print > "$LIST"
of_list() { tr '\n' '\0' < "$LIST" | xargs -0 "$@"; }
search() { LC_ALL=C grep -iE -f "$ACTIVE" "$@"; }

pictures="$(grep -iE '\.(pdf|png|jpe?g|gif|webp|heic|tiff?|ico)$' "$LIST" || true)"
seen=""
if [ -n "$pictures" ]; then
	command -v swift > /dev/null || { echo "error: pictures and PDF cannot be checked without swift (macOS)" >&2; exit 2; }
	seen="$(swift "$TOOLS/text_of.swift" <<< "$pictures")" || { echo "error: not all pictures and PDF could be checked" >&2; exit 2; }
fi

# grep exits 1 without matches (xargs then reports non-zero), so decide by the output.
hits="$(
	search "$LIST" | sed 's/$/: in the name/' || true
	of_list env LC_ALL=C grep -nHIiE -f "$ACTIVE" -- || true
	# Of binary files only what fits is shown.
	of_list grep -lI . -- | grep -vxF -f - "$LIST" | tr '\n' '\0' | LC_ALL=C xargs -0 grep -aoHiE -f "$ACTIVE" -- || true
	grep '\.gz$' "$LIST" | while IFS= read -r f; do gzip -cd "$f" | search -a | sed "s|^|$f:|" || true; done || true
	search <<< "$seen" || true
	grep ':GPS position in the picture$' <<< "$seen" || true
)"
if [ -n "$hits" ]; then
	printf '%s\n' "$hits" | cut -c1-200
	echo "check_private: private data found in $(printf '%s\n' "$hits" | cut -d: -f1 | sort -u | wc -l | tr -d ' ') file(s)" >&2
	exit 1
fi
echo "check_private: OK, no hits in $DIR ($(wc -l < "$LIST" | tr -d ' ') files with their names, $(grep -c . <<< "$pictures" || true) pictures and PDF)"
