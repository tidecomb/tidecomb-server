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
#   Phase 3 (macOS, $99 account): pass DEVELOPER_ID=... to Developer-ID sign +
#           hardened-runtime; notarize/staple separately (see README).
#
# Usage:
#   ./packaging/macos/build-dmg.sh                 # ad-hoc (local) build
#   VERSION=0.1.0 ./packaging/macos/build-dmg.sh
#   DEVELOPER_ID="Developer ID Application: Name (TEAMID)" ./packaging/macos/build-dmg.sh
#
# Env knobs: VERSION, ARCH (arm64|amd64, default arm64), DEVELOPER_ID, SKIP_DMG.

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

is_macos() { [ "$(uname -s)" = "Darwin" ]; }
log()      { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
warn()     { printf '\033[1;33m warn:\033[0m %s\n' "$*" >&2; }

# --- Phase 1: cross-compile tidecomb + stage the .app tree (any OS) ----------------
if [ ! -d "$ROOT/web/dist" ] || [ -z "$(ls -A "$ROOT/web/dist" 2>/dev/null)" ]; then
    warn "web/dist is empty — run 'make web' first so the dashboard is embedded."
fi

log "Building tidecomb for darwin/$ARCH (version $VERSION)"
rm -rf "$APPDIR"
mkdir -p "$CONTENTS/MacOS" "$CONTENTS/Helpers" "$CONTENTS/Resources/licenses"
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

# License texts for the bundled GPL/LGPL tools (see licenses/README.md).
cp -f "$HERE/licenses/"*.txt "$CONTENTS/Resources/licenses/" 2>/dev/null || \
    warn "no license texts in packaging/macos/licenses/ — required before distribution."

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

# --- license texts ----------------------------------------------------------
# Distributing the GPL/LGPL helpers obliges us to ship their licenses. Take
# them from the packages actually bundled wherever they carry one, so the
# texts track the versions shipped instead of drifting from a committed copy.
# ffmpeg and libheif are stock Homebrew installs and carry their own COPYING
# files in the Cellar; the two that ship no usable license file (the kid3
# cask, and exiftool's Artistic option — its README states the terms but
# contains no license text) are committed under licenses/ and were copied in
# Phase 1.
log "Collecting license texts"
collect_license() {  # $1 = source path, $2 = destination filename
    [ -f "$1" ] && cp -f "$1" "$CONTENTS/Resources/licenses/$2"
}
keg() {  # $1 = component; the versioned folder inside its unpacked bottle
    local found=("$PINNED/$1"/*/*)
    printf '%s' "${found[0]}"
}
collect_license "$(keg ffmpeg)/COPYING.GPLv3"      ffmpeg-GPLv3-LICENSE.txt
collect_license "$(keg ffmpeg)/COPYING.LGPLv3"     ffmpeg-LGPLv3-LICENSE.txt
collect_license "$(keg ffmpeg)/LICENSE.md"         ffmpeg-LICENSE.md
collect_license "$(keg libheif)/COPYING"           libheif-LICENSE.txt
collect_license "$(keg libde265)/COPYING"          libde265-LICENSE.txt
collect_license "$(keg x264)/COPYING"              x264-LICENSE.txt
collect_license "$(keg x265)/COPYING"              x265-LICENSE.txt
# exiftool ships its copyright/license statement in README, not a separate file.
collect_license "$(keg exiftool)/README"           exiftool-README.txt
collect_license "$(keg whisper.cpp)/LICENSE"       whisper-cpp-LICENSE.txt
collect_license "$(keg ggml)/LICENSE"              ggml-LICENSE.txt

# An index, so someone auditing the app can see what covers what without
# having to work it out from the filenames.
cat > "$CONTENTS/Resources/licenses/README.txt" <<EOF
Tidecomb bundles the third-party tools below in Contents/Helpers. Each is
an independent executable invoked at runtime and is never linked into the
application itself.

Copyleft components (source availability applies):

  ffmpeg, ffprobe     GPL-3       stock Homebrew build (includes the
                                  libx264/libx265 encoders; ffmpeg-GPLv3-
                                  LICENSE.txt, ffmpeg-LICENSE.md)
  libx264             GPL-2.0+    x264-LICENSE.txt (linked by ffmpeg)
  libx265             GPL-2.0+    x265-LICENSE.txt (linked by ffmpeg and by
                                  libheif's HEIC encoder, unused here)
  libheif             LGPL-3,     stock Homebrew build, links libx265 for
                      +GPL x265   HEIC encoding this app never performs
                                  (libheif-LICENSE.txt)
  libde265            LGPL        libde265-LICENSE.txt
  exiftool            Artistic    exiftool-README.txt (upstream statement),
                      or GPL-1+   exiftool-Artistic-LICENSE.txt
                                  (shipped as Perl source in
                                  Contents/Resources/exiftool)
  kid3-cli,           GPL-2.0+    kid3-LICENSE.txt
  libkid3-core,
  libtaglibmetadata               (kid3's tag-handler plugin, in
                                  Contents/Helpers/kid3/PlugIns; statically
                                  links TagLib, LGPL-2.1 or MPL-1.1)
  Qt Core, Network,   LGPL-3      COPYING.LGPLv3 (Qt Open Source Edition,
  Xml                             The Qt Company Ltd and contributors).
                                  Dynamically linked; may be replaced by
                                  substituting the frameworks in
                                  Contents/Helpers/kid3/Frameworks.

Permissively licensed, bundled without copyleft obligation: dav1d, libaom,
libjpeg-turbo, libpng, libtiff, libwebp, libsharpyuv, brotli, and ffmpeg's
other non-copyleft codec libraries.

  czkawka_cli         MIT         perceptual similar-media detection
                                   (czkawka-LICENSE.txt). Downloaded prebuilt
                                   from upstream's GitHub release, not built
                                   from Homebrew, so it links Helpers/lib's
                                   libheif/libdav1d rather than a Cellar copy.
                                   Its GPL-3.0 GUI siblings (Krokiet, Cedinia)
                                   are not bundled or used.

  whisper-cli,        MIT         speech-to-text transcription
  libwhisper,                     (whisper-cpp-LICENSE.txt, ggml-LICENSE.txt).
  libggml,                        ggml's compute backends — Metal, and all
  libggml-base,                   three Apple Silicon CPU variants — are
  libggml-metal.so,               also bundled, separately from the rest:
  libggml-cpu-apple_*.so          each is a runtime-dlopen'd plugin rather
                                   than a linked dependency, so they needed
                                   their own copy step, a patched search
                                   path baked into libggml.dylib, and (for
                                   Metal specifically) an environment
                                   variable at exec time — all to be found
                                   off the machine that built them (see
                                   internal/whisper/whisper.go). No BLAS
                                   backend is bundled; unlike CPU and
                                   Metal, it is not yet measured on macOS.

Each component is an independent program or library bundled unmodified —
none of it is a derivative work of Tidecomb's own code, which is exec'd
against these tools rather than linked to them (mere aggregation). That does
not waive the source-availability duty attached to distributing the GPL/LGPL
binaries themselves: corresponding source is available as a release asset —
run \`task macos:sources\` — and the exact tool versions bundled, with a link
to their source, are also listed on this server's Settings > Server page.
EOF

# --- signing ----------------------------------------------------------------
if [ -n "${DEVELOPER_ID:-}" ]; then
    log "Signing with Developer ID + hardened runtime"
    SIGN=(codesign --force --timestamp --options runtime \
          --entitlements "$HERE/entitlements.plist" --sign "$DEVELOPER_ID")
else
    log "Ad-hoc signing for LOCAL use (no Apple account)"
    SIGN=(codesign --force --sign -)
fi
# Sign inside-out: frameworks (as bundles, not loose files), then dylibs and
# helper executables, then tidecomb, and the .app last so its seal covers them all.
while IFS= read -r fw; do
    "${SIGN[@]}" "$fw"
done < <(find "$CONTENTS/Helpers" -type d -name '*.framework')

while IFS= read -r bin; do
    case "$bin" in *.framework/*) continue ;; esac   # already sealed above
    "${SIGN[@]}" "$bin"
done < <(find "$CONTENTS/Helpers" \( -type f -perm -u+x -o -name '*.dylib' \) ! -name '*.pm')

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
rm -f "$DMG"
STAGE="$(mktemp -d)"
cp -R "$APPDIR" "$STAGE/"
ln -s /Applications "$STAGE/Applications"
hdiutil create -volname "$APP_NAME" -srcfolder "$STAGE" -ov -format UDZO "$DMG" >/dev/null
rm -rf "$STAGE"

log "Done: $DMG"
if [ -z "${DEVELOPER_ID:-}" ]; then
    cat <<'EOF'

This is an AD-HOC build: runs locally, but NOT distributable (other Macs will
block it at Gatekeeper). For distribution, set DEVELOPER_ID and then notarize:
  xcrun notarytool submit <dmg> --keychain-profile <profile> --wait
  xcrun stapler staple <dmg>
EOF
fi
