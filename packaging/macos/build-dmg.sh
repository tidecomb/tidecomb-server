#!/usr/bin/env bash
#
# Assemble Tidecomb Server.app and (on macOS) a distributable .dmg.
#
# Phased by what each environment can do — see
# TC-0003:
#
#   Phase 1 (Linux or macOS): cross-compile `tidecomb` and stage the .app tree.
#   Phase 2 (macOS, no Apple account): compile the Swift wrapper, bundle the
#           arm64 media tools, ad-hoc sign, and build the DMG for LOCAL testing.
#   Phase 3 (macOS, $99 account): DEVELOPER_ID=... signs with Developer ID and
#           the hardened runtime. release.py drives this, then notarizes.
#
# Usage:
#   ./packaging/macos/build-dmg.sh                 # ad-hoc (local) build
#   VERSION=0.1.0 ./packaging/macos/build-dmg.sh
#   DEVELOPER_ID="Developer ID Application: Name (TEAMID)" ./packaging/macos/build-dmg.sh
#
# Env knobs: VERSION, ARCH (arm64|amd64, default arm64), DEVELOPER_ID, SKIP_DMG,
# SKIP_LICENSES (no license texts in the app; only with SKIP_DMG and no
# DEVELOPER_ID, so a build that can be handed on always has them).

set -euo pipefail

# --- config -----------------------------------------------------------------
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
cd "$ROOT"

# "Server" tells it apart from the macOS client, which is "Tidecomb.app"
# (com.tidecomb.mediaclient) and would otherwise share its name and its folder in
# /Applications. Keep the bundle id stable once released: macOS keys permissions to it.
APP_NAME="Tidecomb Server"
BUNDLE="Tidecomb Server.app"
BUNDLE_ID="com.tidecomb.mediaserver"
ARCH="${ARCH:-arm64}"                                   # arm64 (Apple Silicon) first
VERSION="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)}"
# CFBundleShortVersionString/CFBundleVersion must be period-separated integers
# or Apple rejects the bundle at notarization. The repo carries no tags yet, so
# `git describe --always` yields a bare commit hash — not a version. Fall back
# to 0.0.0 and let the descriptive VERSION identify the build in the filename.
# Pass VERSION=x.y.z explicitly for a real release.
SHORT_VERSION="${VERSION#v}"; SHORT_VERSION="${SHORT_VERSION%%-*}"
case "$SHORT_VERSION" in
    ''|*[!0-9.]*|*..*|.*|*.) SHORT_VERSION="0.0.0" ;;
esac

OUT="$ROOT/dist/macos"
APPDIR="$OUT/$BUNDLE"
CONTENTS="$APPDIR/Contents"

# The third-party tools come from the downloads pinned by version and SHA-256 in
# pins.json, never from what is installed on the build Mac: a `brew upgrade`
# there would otherwise change what ships, and a bottle poured on a newer macOS
# raises the oldest one the app runs on. pins.py fetches and verifies them,
# bundle.py copies them in and rewrites their library references.
#
# FFmpeg here is a GPL-3.0 build (it includes the libx264/libx265 encoders) and
# libheif links GPL x265 for HEIC encoding this project does not use. Bundling
# the stock builds, not our own decode-only LGPL ones, was a deliberate call
# (2026-08-21): kid3-cli is GPL anyway, and H.265 re-encoding needs libx265.
#
# The oldest macOS the app runs on. Must match LSMinimumSystemVersion in
# Info.plist and the bottle tag in pins.py.
MIN_MACOS=26.0

if [ -n "${SKIP_LICENSES:-}" ] && { [ -z "${SKIP_DMG:-}" ] || [ -n "${DEVELOPER_ID:-}" ]; }; then
    echo "build-dmg: SKIP_LICENSES is only for a local app: set SKIP_DMG and no DEVELOPER_ID" >&2
    exit 1
fi

is_macos() { [ "$(uname -s)" = "Darwin" ]; }
log()      { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
warn()     { printf '\033[1;33m warn:\033[0m %s\n' "$*" >&2; }

# --- Phase 1: cross-compile tidecomb + stage the .app tree (any OS) ----------------
if [ ! -d "$ROOT/web/dist" ] || [ -z "$(ls -A "$ROOT/web/dist" 2>/dev/null)" ]; then
    warn "web/dist is empty — run 'task build:web' first so the dashboard is embedded."
fi

log "Building tidecomb for darwin/$ARCH (version $VERSION)"
rm -rf "$APPDIR"
mkdir -p "$CONTENTS/MacOS" "$CONTENTS/Helpers" "$CONTENTS/Resources"
# The wrapper and the server are stamped for MIN_MACOS. Left alone they take the
# build Mac's own version.
GOOS=darwin GOARCH="$ARCH" MACOSX_DEPLOYMENT_TARGET="$MIN_MACOS" \
    CGO_CFLAGS="-O2 -g -mmacosx-version-min=$MIN_MACOS" \
    CGO_LDFLAGS="-O2 -g -mmacosx-version-min=$MIN_MACOS" \
    go build -trimpath -o "$CONTENTS/MacOS/tidecomb-server" ./cmd/tidecomb

log "Writing Info.plist"
sed -e "s/__SHORT_VERSION__/$SHORT_VERSION/" \
    -e "s/__BUNDLE_VERSION__/$SHORT_VERSION/" \
    "$HERE/Info.plist" > "$CONTENTS/Info.plist"

# App icon (Finder, the DMG, the "About" panel, Login Items). The app is a
# menu-bar accessory, so it never shows in the Dock. Rebuilt from the same
# artwork as the client's asset catalog: iconutil -c icns on a 16..1024 px set.
cp -f "$HERE/AppIcon.icns" "$CONTENTS/Resources/AppIcon.icns"
# Menu-bar glyph: a template image (black on transparent) at 1x and 2x.
cp -f "$HERE/StatusIconTemplate.png" "$HERE/StatusIconTemplate@2x.png" "$CONTENTS/Resources/"

if ! is_macos; then
    log "Staged $BUNDLE tree at $APPDIR"
    cat <<EOF

Phase 1 complete (staged on $(uname -s)). Remaining steps require macOS:
  - compile the Swift wrapper into Contents/MacOS/TidecombServer
  - bundle the arm64 media tools into Contents/Helpers (+ their dylibs)
  - ad-hoc sign (local) or Developer-ID sign + notarize (distribution)
  - build the .dmg
Re-run this script on the M4 to finish. See packaging/macos/README.md.
EOF
    exit 0
fi

# --- Phase 2: compile wrapper, bundle helpers, sign, DMG (macOS) -------------
[ "$ARCH" = "arm64" ] || { echo "build-dmg: pins.json holds arm64 downloads only (ARCH=$ARCH)" >&2; exit 1; }

log "Compiling menu-bar wrapper (swiftc)"
swiftc -O -target "arm64-apple-macosx$MIN_MACOS" -o "$CONTENTS/MacOS/TidecombServer" \
  "$HERE/TidecombApp/main.swift" "$HERE/TidecombApp/EnvFile.swift" "$HERE/TidecombApp/AdvancedSettings.swift"

log "Fetching and verifying the pinned downloads"
PINNED="$OUT/pins"
python3 -I "$HERE/pins.py" extract "$ROOT/.cache/macos-pins" "$PINNED"

log "Bundling media tools into Contents/Helpers"
python3 -I "$HERE/bundle.py" "$PINNED" "$CONTENTS"

# --- license texts and source list ------------------------------------------
if [ -n "${SKIP_LICENSES:-}" ]; then
    log "Skipping license texts and the source list (local build)"
else
    log "Writing license texts and the source list"
    python3 -I "$HERE/licenses.py" "$PINNED" "$CONTENTS" "$ROOT/.cache/macos-pins" "$VERSION"
fi

# --- signing ----------------------------------------------------------------
if [ -n "${DEVELOPER_ID:-}" ]; then
    log "Signing with Developer ID + hardened runtime"
    # No entitlements. Every library in the app is signed by the same team, so
    # library validation can stay on; add an entitlement only for a failure seen
    # on a signed build.
    SIGN=(codesign --force --timestamp --options runtime --sign "$DEVELOPER_ID")
else
    log "Ad-hoc signing for LOCAL use (no Apple account)"
    SIGN=(codesign --force --sign -)
fi
# Sign inside-out: loose binaries, then frameworks (as bundles), then tidecomb,
# and the .app last so its seal covers them all. Binaries are found by content,
# not by name or mode. signing.py checks the result of a Developer ID build.
while IFS= read -r bin; do
    case "$bin" in *.framework/*) continue ;; esac   # sealed with its framework
    if file -b "$bin" | grep -q 'Mach-O'; then
        "${SIGN[@]}" "$bin"
    fi
done < <(find "$CONTENTS/Helpers" -type f)

while IFS= read -r fw; do
    "${SIGN[@]}" "$fw"
done < <(find "$CONTENTS/Helpers" -type d -name '*.framework')

"${SIGN[@]}" "$CONTENTS/MacOS/tidecomb-server"
"${SIGN[@]}" "$APPDIR"

if [ -n "${SKIP_DMG:-}" ]; then
    log "Built (unsigned-dmg skipped): $APPDIR"
    exit 0
fi

# --- DMG --------------------------------------------------------------------
DMG="$OUT/Tidecomb-Server-$VERSION-$ARCH.dmg"
# The filename carries the git description, so every commit would otherwise
# leave another ~45 MB DMG behind in dist/. These are reproducible build
# output (dist/ is gitignored), so drop older ones for this arch rather than
# quietly accumulating them.
for old in "$OUT"/Tidecomb-*-"$ARCH".dmg; do
    [ -e "$old" ] && [ "$old" != "$DMG" ] || continue
    log "Removing superseded $(basename "$old")"
    rm -f "$old"
done
log "Building $DMG"
"$HERE/make-dmg.sh" "$APPDIR" "$DMG"

log "Done: $DMG"
cat <<'EOF'

This image is for local testing: it is not notarized, so other Macs block it at
Gatekeeper. A release is made by `task release:macos:build`.
EOF
