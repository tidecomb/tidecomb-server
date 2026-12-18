#!/usr/bin/env bash
#
# Put a built app into a compressed disk image beside an Applications link.
#
#   make-dmg.sh <app> <output.dmg>
#
# Separate from build-dmg.sh because a release makes the image only after the
# app has been notarized and stapled.

set -euo pipefail

[ $# -eq 2 ] || { echo "usage: make-dmg.sh <app> <output.dmg>" >&2; exit 2; }
APP="$1"
DMG="$2"
STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT
# ditto keeps signatures and a stapled ticket as they are.
ditto "$APP" "$STAGE/$(basename "$APP")"
ln -s /Applications "$STAGE/Applications"
rm -f "$DMG"
diskutil image create from --format UDZO --volumeName "$(basename "$APP" .app)" "$STAGE" "$DMG" >/dev/null
