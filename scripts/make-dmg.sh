#!/bin/sh
# Usage: make-dmg.sh <version>
# Packs dist/ADSBWatch.app (from make-app.sh) into dist/ADSBWatch-<version>.dmg
# with a link to /Applications and the installation notes.
set -eu
cd "$(dirname "$0")/.."
VERSION="${1:-0.0.0-dev}"
[ -d dist/ADSBWatch.app ] || { echo "ERROR: dist/ADSBWatch.app missing (make app)"; exit 1; }

rm -rf dist/dmg-staging
mkdir -p dist/dmg-staging
cp -R dist/ADSBWatch.app dist/dmg-staging/ADSBWatch.app
ln -s /Applications dist/dmg-staging/Programme
cp dmg/ANLEITUNG.txt dist/dmg-staging/ANLEITUNG.txt

OUT="dist/ADSBWatch-$VERSION.dmg"
rm -f "$OUT"
hdiutil create -volname "ADSBWatch" -srcfolder dist/dmg-staging -fs HFS+ -format UDZO -ov "$OUT" >/dev/null
rm -rf dist/dmg-staging
hdiutil verify "$OUT" >/dev/null
echo "OK: $OUT ($(du -h "$OUT" | cut -f1))"
