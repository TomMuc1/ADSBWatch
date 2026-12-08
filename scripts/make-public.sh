#!/bin/bash
# Build the public source tree from the committed files of this repository.
# Usage: make-public.sh <target-dir>
# Only paths on the allow list below are copied (from HEAD, not the working tree).
# The target keeps its own .git; everything else in it is replaced.
# Afterwards check-private.sh runs on the target and the script fails on any hit.
set -euo pipefail

# Allow list: directories and files that are published. Everything else stays private.
ALLOW=(
	cmd internal pi scripts menubar dmg docs
	testdata/sample.ndjson testdata/sample-readsb.ndjson testdata/reflist testdata/sysinfo
	testdata/receiver.json testdata/stats-fa.json testdata/stats-readsb.json testdata/status-piaware.json
	Makefile go.mod go.sum .gitignore LICENSE THIRD_PARTY.md README.md
)
# Committed but never published (pathspecs for git archive).
EXCLUDE=(
	":(exclude)menubar/KNOWN-ISSUES.md"
)

[ $# -eq 1 ] || { echo "usage: $0 <target-dir>" >&2; exit 2; }
SRC="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$1"
TARGET="$(cd "$1" && pwd)"

# Inside the source repository only public/ is allowed (it is in .gitignore; files come from HEAD, not the tree).
if [ "$TARGET" = "$SRC" ] || { [[ "$TARGET/" == "$SRC/"* ]] && [ "$TARGET" != "$SRC/public" ]; }; then
	echo "error: target must be $SRC/public or outside the source repository" >&2; exit 2
fi
# Refuse to empty a folder that does not look like an earlier public tree.
if [ -n "$(ls -A "$TARGET")" ] && [ ! -d "$TARGET/.git" ]; then
	echo "error: $TARGET is not empty and has no .git – refusing to replace its contents" >&2; exit 2
fi
if [ -e "$TARGET/SPEC.md" ] || [ -e "$TARGET/FORTSCHRITT.md" ]; then
	echo "error: $TARGET looks like the private repository" >&2; exit 2
fi

cd "$SRC"
if [ -n "$(git status --porcelain -- "${ALLOW[@]}")" ]; then
	echo "warning: uncommitted changes in published paths are NOT included (copying HEAD)" >&2
fi

find "$TARGET" -mindepth 1 -maxdepth 1 ! -name .git -exec rm -rf {} +
git archive --format=tar HEAD -- "${ALLOW[@]}" "${EXCLUDE[@]}" | tar -x -C "$TARGET"
echo "make-public: $(cd "$TARGET" && find . -path ./.git -prune -o -type f -print | wc -l | tr -d ' ') files in $TARGET (from $(git rev-parse --short HEAD))"

"$SRC/scripts/check-private.sh" "$TARGET"
