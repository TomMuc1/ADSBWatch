#!/bin/bash
# Build dist/adsbwatch_pi_<version>.tar.gz (arm64 and armhf binaries + installer).
set -euo pipefail
USAGE="usage: make_pi.sh <version> <version of dump1090-aw>"
VERSION="${1:?$USAGE}"
RECEIVER="dump1090-aw-pi-${2:?$USAGE}.tar.gz"
cd "$(dirname "$0")/.."
RECEIVER_FILE="../adsb_receiver/dist/$RECEIVER"
if [ ! -f "$RECEIVER_FILE" ]; then
	echo "error: $RECEIVER_FILE not found. Build it there or get it from https://github.com/TomMuc1/dump1090-aw/releases" >&2
	exit 1
fi
NAME="adsbwatch_pi_$VERSION"
CHROME="${CHROME:-/Applications/Google Chrome.app/Contents/MacOS/Google Chrome}"
if [ ! -x "$CHROME" ]; then
	echo "error: Google Chrome is needed to create the PDF manuals (not found: $CHROME)." >&2
	echo "Install it or set CHROME to a Chrome/Chromium binary." >&2
	exit 1
fi
STAGE="dist/$NAME/adsbwatch_installer"
rm -rf "dist/$NAME" "dist/$NAME.tar.gz"
mkdir -p "$STAGE"
for a in arm64 armhf; do
	install -m 0755 "build/linux-$a/adsbwatchd" "$STAGE/adsbwatchd_$a"
done
install -m 0755 pi/install.sh "$STAGE/install.sh"
install -m 0644 pi/adsbwatchd.service "$STAGE/adsbwatchd.service"
install -m 0644 pi/README.txt "$STAGE/README.txt"
install -m 0755 pi/receiver_helper.sh pi/open_page.sh "$STAGE"
install -m 0644 pi/adsbwatch_receiver.socket pi/adsbwatch_receiver@.service pi/adsbwatch_update@.service "$STAGE"
tar -xzf "$RECEIVER_FILE" -C "$STAGE" # the folder dump1090-aw-installer
[ -f "$STAGE/dump1090-aw-installer/install.sh" ] || { echo "error: no installer in $RECEIVER" >&2; exit 1; }
# Manual: PDF created at build time from the page the service serves at /manual.html.
make_pdf() {
	rm -f "$2"
	"$CHROME" --headless=new --disable-gpu --no-pdf-header-footer --print-to-pdf="$2" "file://$PWD/$1" >/dev/null 2>&1 || true
	[ -s "$2" ] || { echo "error: could not create $2 from $1" >&2; exit 1; }
	chmod 0644 "$2"
}
make_pdf internal/web/static/manual.html "$STAGE/MANUAL.pdf"
# The same PDF is tracked in git so that README and release text can link to it.
install -m 0644 "$STAGE/MANUAL.pdf" docs/MANUAL.pdf
# COPYFILE_DISABLE: no macOS "._" files in the archive.
# --no-xattrs (bsdtar): no LIBARCHIVE.xattr.* warnings on the Pi.
COPYFILE_DISABLE=1 tar --no-xattrs --uid 0 --gid 0 -czf "dist/$NAME.tar.gz" -C "dist/$NAME" adsbwatch_installer
# update.json: ADSBWatch finds the version with it and checks the package. It is uploaded with the package.
SCHEMAS="$(mktemp)"
trap 'rm -f "$SCHEMAS"' EXIT
go run ./cmd/adsbwatchd schema > "$SCHEMAS"
go run ./cmd/updatekey make "$VERSION" "dist/$NAME.tar.gz" "$SCHEMAS" "dist/update_$VERSION/update.json"
if [ -f "dist/update_$VERSION/update.json" ]; then
	go run ./cmd/updatekey verify "dist/update_$VERSION/update.json" "dist/$NAME.tar.gz"
fi
echo "OK: dist/$NAME.tar.gz ($(du -h "dist/$NAME.tar.gz" | cut -f1))"
