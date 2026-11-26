#!/bin/bash
# Build dist/adsbwatch-pi-<version>.tar.gz (linux/arm64 binary + installer).
set -euo pipefail
VERSION="${1:?usage: make-pi.sh <version>}"
cd "$(dirname "$0")/.."
NAME="adsbwatch-pi-$VERSION"
CHROME="${CHROME:-/Applications/Google Chrome.app/Contents/MacOS/Google Chrome}"
if [ ! -x "$CHROME" ]; then
	echo "error: Google Chrome is needed to create the PDF manuals (not found: $CHROME)." >&2
	echo "Install it or set CHROME to a Chrome/Chromium binary." >&2
	exit 1
fi
STAGE="dist/$NAME/adsbwatch-installer"
rm -rf "dist/$NAME" "dist/$NAME.tar.gz"
mkdir -p "$STAGE"
install -m 0755 build/linux-arm64/adsbwatchd "$STAGE/adsbwatchd"
install -m 0755 pi/install.sh "$STAGE/install.sh"
install -m 0644 pi/adsbwatchd.service "$STAGE/adsbwatchd.service"
install -m 0644 pi/README.txt "$STAGE/README.txt"
install -m 0644 pi/ANLEITUNG.de.txt "$STAGE/ANLEITUNG.de.txt"
# Short manuals: PDF created from HTML at build time (not tracked in git).
make_pdf() {
	rm -f "$2"
	"$CHROME" --headless=new --disable-gpu --no-pdf-header-footer --print-to-pdf="$2" "file://$PWD/$1" >/dev/null 2>&1 || true
	[ -s "$2" ] || { echo "error: could not create $2 from $1" >&2; exit 1; }
	chmod 0644 "$2"
}
make_pdf pi/MANUAL.html "$STAGE/MANUAL.pdf"
make_pdf pi/ANLEITUNG.de.html "$STAGE/ANLEITUNG.de.pdf"
# COPYFILE_DISABLE: no macOS "._" files in the archive.
# --no-xattrs (bsdtar): no LIBARCHIVE.xattr.* warnings on the Pi.
COPYFILE_DISABLE=1 tar --no-xattrs --uid 0 --gid 0 -czf "dist/$NAME.tar.gz" -C "dist/$NAME" adsbwatch-installer
echo "OK: dist/$NAME.tar.gz ($(du -h "dist/$NAME.tar.gz" | cut -f1))"
