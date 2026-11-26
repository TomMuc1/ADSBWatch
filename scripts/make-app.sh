#!/bin/sh
# Usage: make-app.sh <version>
# Builds dist/ADSBWatch.app from build/adsbwatchd (Go service) and menubar/main.swift
# (compiled with swiftc, no Xcode needed), checks minos <= 10.14 and signs ad hoc (SPEC 10).
set -eu
cd "$(dirname "$0")/.."
VERSION="${1:-0.0.0-dev}"
APP=dist/ADSBWatch.app
[ -x build/adsbwatchd ] || { echo "ERROR: build/adsbwatchd missing (make build)"; exit 1; }

rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources" build
swiftc -O -target x86_64-apple-macos10.14 menubar/*.swift -o build/ADSBWatch
cp build/ADSBWatch "$APP/Contents/MacOS/ADSBWatch"
cp build/adsbwatchd "$APP/Contents/Resources/adsbwatchd"
cp menubar/AppIcon.icns "$APP/Contents/Resources/AppIcon.icns"
sed "s/@VERSION@/$VERSION/g" menubar/Info.plist.in > "$APP/Contents/Info.plist"
plutil -lint "$APP/Contents/Info.plist" >/dev/null

./scripts/check-minos.sh 10.14 "$APP/Contents/MacOS/ADSBWatch" "$APP/Contents/Resources/adsbwatchd"
codesign --force --deep -s - "$APP"
codesign --verify --deep --strict "$APP"
echo "OK: $APP (Version $VERSION)"
