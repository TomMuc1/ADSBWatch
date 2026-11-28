#!/bin/bash
# Build dist/adsbwatch-pi-<version>.tar.gz (arm64 and armhf binaries + installer).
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
for a in arm64 armhf; do
	install -m 0755 "build/linux-$a/adsbwatchd" "$STAGE/adsbwatchd-$a"
done
install -m 0755 pi/install.sh "$STAGE/install.sh"
install -m 0644 pi/adsbwatchd.service "$STAGE/adsbwatchd.service"
install -m 0644 pi/README.txt "$STAGE/README.txt"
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
COPYFILE_DISABLE=1 tar --no-xattrs --uid 0 --gid 0 -czf "dist/$NAME.tar.gz" -C "dist/$NAME" adsbwatch-installer
echo "OK: dist/$NAME.tar.gz ($(du -h "dist/$NAME.tar.gz" | cut -f1))"
