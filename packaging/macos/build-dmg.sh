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

# Helpers are stock Homebrew binaries — ffmpeg, ffprobe, heif-convert,
# heif-thumbnailer, whisper-cli — plus exiftool (a Perl script) and kid3-cli
# (links Qt frameworks), which stay special-cased below for their own
# reasons. Anything in HELPERS gets a dylibbundler pass.
#
# whisper-cli additionally needs its ggml compute backends bundled by
# hand: they are dlopen'd by name at runtime rather than linked, so
# dylibbundler's dependency walk never sees them, and a bundled
# whisper-cli without them finds zero backends and cannot run at all —
# not slow, non-functional (measured 2026-09-03). Both a CPU backend and
# Metal are required — CPU is not an optional fallback, whisper_init
# wants one registered even when Metal does the actual compute. Handled
# in its own block below, which also patches a compiled-in Homebrew-only
# path inside libggml.dylib; see whisperEnv in internal/whisper/whisper.go
# for the full mechanism.
#
# ffmpeg is GPL-3.0 this way (Homebrew enables libx264/libx265) and libheif
# links GPL-2.0+ x265 for HEIC encoding this project doesn't use — bundling
# them anyway, rather than building a decode/copy-only LGPL variant ourselves,
# was a deliberate call (2026-08-21): kid3-cli was already GPL, so the earlier
# from-source build never kept the *product* GPL-free, only these two
# components' own classification tidier, at the cost of a real maintenance
# surface (dylibbundler search-order traps, a 40s+25s build step, checksums to
# bump every release). It also blocked a planned feature — H.265 re-encoding
# of phone video to shrink library size needs libx265, which the LGPL-only
# build deliberately excluded. See the licensing section of
# TC-0003 and
# docs/user/deploy-macos.md for the full argument and the source-code
# obligation this bundling carries (discharged via `task macos:sources` +
# links surfaced on Settings > Server, not by re-hosting tarballs).
HELPERS=(ffmpeg ffprobe heif-convert heif-thumbnailer czkawka_cli whisper-cli)

# czkawka_cli is the odd one out in HELPERS: it is downloaded directly from
# upstream's GitHub release rather than `command -v`'d off Homebrew (see the
# czkawka_cli branch inside the loop below). Homebrew's own `czkawka` formula
# builds the whole suite — czkawka_cli, czkawka_gui, krokiet, cedinia — off one
# formula, so `brew install czkawka` drags in a full GTK4 stack (gtk4, cairo,
# pango, librsvg, harfbuzz, graphene, adwaita-icon-theme...) that only the GUI
# needs; the CLI alone does not link any of it. Going straight to upstream's
# prebuilt `mac_czkawka_cli_*` asset avoids that entirely and mirrors what the
# Dockerfile already does on Linux for the same reason (distro packages lag
# badly, and only the upstream binary offers the HEIC/AVIF-capable variant).
# It was previously missing from this bundle altogether — no licensing or
# size reason, just never added — even though it's MIT (its GPL-3.0 GUI
# siblings Krokiet/Cedinia are not used here) and Linux/Windows already carry
# it. See internal/similar/similar.go and packaging/windows/README.md.
#
# CZKAWKA_VERSION should track the Dockerfile's ARG of the same name so all
# three platforms run the same czkawka release. Bumping it means recomputing
# CZKAWKA_SHA256_ARM64 — upstream publishes no checksum file.
CZKAWKA_VERSION=12.0.1
CZKAWKA_SHA256_ARM64=cfe0fbc66042414bd5b4603446ff1614a006fc4e067183df0451df8d8c32a31d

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
GOOS=darwin GOARCH="$ARCH" go build -trimpath -o "$CONTENTS/MacOS/tidecomb-server" ./cmd/tidecomb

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
log "Compiling menu-bar wrapper (swiftc)"
swiftc -O -o "$CONTENTS/MacOS/TidecombServer" \
  "$HERE/TidecombApp/main.swift" "$HERE/TidecombApp/EnvFile.swift" "$HERE/TidecombApp/AdvancedSettings.swift"

log "Bundling media tools into Contents/Helpers"
BREW_PREFIX="$(brew --prefix 2>/dev/null || echo /opt/homebrew)"
MISSING=()

# Homebrew installs its binaries read-only; install_name_tool (via
# dylibbundler) and codesign both need to write to the copy.
copy_helper() {  # $1 = source path, $2 = destination name
    cp -f "$1" "$CONTENTS/Helpers/$2"
    chmod u+w "$CONTENTS/Helpers/$2"
}

for tool in "${HELPERS[@]}"; do
    if [ "$tool" = "czkawka_cli" ]; then
        case "$ARCH" in
            arm64) czsha="$CZKAWKA_SHA256_ARM64" ;;
            # Upstream ships no macOS build for any other arch (arm64 only,
            # same as this DMG's own default and current scope — Intel is
            # already "not covered" per the release runbook).
            *) warn "czkawka_cli: no upstream macOS build for $ARCH — skipping"
               MISSING+=(czkawka_cli); continue ;;
        esac
        # Cached under the repo's gitignored .cache/, keyed by version and
        # asset name. The pin plus the digest mean the bytes can never
        # change for a given version, so re-downloading on every
        # `task macos:reinstall` bought nothing. A cached copy is re-verified
        # on each use, so a corrupt one is replaced rather than bundled;
        # bumping CZKAWKA_VERSION lands in a fresh directory. Nothing here
        # ever checks upstream for a newer release — that stays a manual bump.
        asset="mac_czkawka_cli_heif_avif_${ARCH}"
        cached="$ROOT/.cache/czkawka/$CZKAWKA_VERSION/$asset"
        dest="$CONTENTS/Helpers/czkawka_cli"
        if [ -f "$cached" ] && echo "${czsha}  ${cached}" | shasum -a 256 -c - >/dev/null 2>&1; then
            log "Using cached czkawka_cli $CZKAWKA_VERSION"
        else
            log "Downloading czkawka_cli $CZKAWKA_VERSION"
            mkdir -p "$(dirname "$cached")"
            if ! curl -fsSL -o "$cached.part" \
                "https://github.com/qarmin/czkawka/releases/download/${CZKAWKA_VERSION}/${asset}"; then
                warn "czkawka_cli: download failed"
                rm -f "$cached.part"; MISSING+=(czkawka_cli); continue
            fi
            if ! echo "${czsha}  ${cached}.part" | shasum -a 256 -c - >/dev/null; then
                warn "czkawka_cli: checksum mismatch, discarding"
                rm -f "$cached.part"; MISSING+=(czkawka_cli); continue
            fi
            mv -f "$cached.part" "$cached"
        fi
        cp -f "$cached" "$dest"
        chmod u+w+x "$dest"
        continue
    fi
    src="$(command -v "$tool" || true)"
    if [ -z "$src" ]; then MISSING+=("$tool"); continue; fi
    copy_helper "$src" "$tool"
done

# whisper-cli's ggml compute backends: not linked dependencies, so
# dylibbundler's walk below never sees them — ggml dlopens each by name at
# runtime, from a directory baked into libggml.dylib at Homebrew's *build*
# time, which does not exist off the machine that built it (measured
# 2026-09-03: a whisper-cli bundled without this loads zero compute
# backends and cannot run at all). Both are required, not either-or: CPU
# is not an optional fallback — whisper_init wants a CPU backend
# registered even when Metal does the actual compute, and crashes
# (GGML_ASSERT(device) failed) at model load otherwise, Metal included.
#
# WHISPER_BACKENDS holds every file that goes in. Three CPU variants,
# because the DMG is built once but Apple Silicon is not one chip —
# ggml's own scoring picks the right one of these three for whichever of
# M1/M2-M3/M4 is actually running, the same way an ordinary Homebrew
# install already does; this code does not need to know which. No BLAS:
# unmeasured on macOS, unlike the CPU/Metal pair below, so it stays out
# rather than being guessed at.
WHISPER_BACKENDS=(libggml-metal.so libggml-cpu-apple_m1.so libggml-cpu-apple_m2_m3.so libggml-cpu-apple_m4.so)
if [ -f "$CONTENTS/Helpers/whisper-cli" ]; then
    # Resolved (not `brew --prefix`'s opt/ symlink): Homebrew's ggml
    # formula bakes #{libexec} — the real Cellar path — into libggml.dylib
    # at build time, and the patch step below has to search for the exact
    # bytes actually compiled in, not an equivalent-but-different symlink
    # path that happens to point at the same directory.
    GGML_LIBEXEC="$(cd "$(brew --prefix ggml 2>/dev/null)/libexec" 2>/dev/null && pwd -P)"
    ok=true
    for f in "${WHISPER_BACKENDS[@]}"; do
        if [ -n "$GGML_LIBEXEC" ] && [ -f "$GGML_LIBEXEC/$f" ]; then
            copy_helper "$GGML_LIBEXEC/$f" "$f"
        else
            ok=false
        fi
    done
    if ! $ok; then
        warn "ggml compute backends not found under \$(brew --prefix ggml)/libexec (brew install ggml) — whisper-cli would have no working backend, so it was not bundled"
        rm -f "$CONTENTS/Helpers/whisper-cli" "$CONTENTS/Helpers/"libggml-*.so
        MISSING+=(whisper-cli)
    fi
fi

# Relocate each helper's Homebrew dylibs into the bundle and rewrite install
# names so the app is self-contained. Requires: brew install dylibbundler.
if command -v dylibbundler >/dev/null 2>&1; then
    # ALL binaries must be fixed in ONE dylibbundler pass. These tools share
    # most of their dylibs, and each invocation appends its -p path as a fresh
    # LC_RPATH to every library it touches — so per-tool passes leave duplicate
    # @executable_path/lib/ entries, and dyld hard-fails on the duplicate
    # ("Library not loaded: ... Reason: duplicate LC_RPATH"), which silently
    # breaks HEIC decode via libheif -> libde265.
    FIX=()
    for tool in "${HELPERS[@]}"; do
        [ -f "$CONTENTS/Helpers/$tool" ] && FIX+=(-x "$CONTENTS/Helpers/$tool")
    done
    # The ggml compute backends are HELPERS-adjacent files rather than
    # HELPERS entries themselves (nothing execs them by name), so they
    # need adding here too — otherwise their own dependency on
    # libggml-base.dylib never gets fixed, and dlopen'ing them at runtime
    # fails.
    for f in "${WHISPER_BACKENDS[@]}"; do
        [ -f "$CONTENTS/Helpers/$f" ] && FIX+=(-x "$CONTENTS/Helpers/$f")
    done
    # -s: some Homebrew libs (notably libx265) are referenced by bare filename
    #     rather than absolute path; with no search path dylibbundler drops
    #     into an endless interactive "does not exist. Try again" prompt.
    #     </dev/null guarantees a scripted build can never block on it.
    [ ${#FIX[@]} -gt 0 ] && dylibbundler -cd -of -b "${FIX[@]}" \
        -d "$CONTENTS/Helpers/lib" -p @executable_path/lib/ \
        -s "$BREW_PREFIX/lib" </dev/null >/dev/null

    # dylibbundler REWRITES each existing LC_RPATH to its -p value rather than
    # replacing the set, so any library shipping more than one rpath ends up
    # with the same path twice. Homebrew's libde265 is exactly that case
    # (@loader_path/../lib + @loader_path/../../lib), and dyld refuses to load
    # a file with a duplicate LC_RPATH — breaking HEIC decode through libheif
    # while every other helper still works. Collapse duplicates before signing
    # (install_name_tool invalidates signatures, so this must precede codesign).
    log "Removing duplicate LC_RPATH entries"
    while IFS= read -r macho; do
        file "$macho" 2>/dev/null | grep -q 'Mach-O' || continue
        while IFS= read -r rp; do
            n=$(otool -l "$macho" | grep -A2 LC_RPATH | grep -c "path $rp ")
            while [ "$n" -gt 1 ]; do
                install_name_tool -delete_rpath "$rp" "$macho" 2>/dev/null || break
                n=$((n - 1))
            done
        done < <(otool -l "$macho" | grep -A2 LC_RPATH | awk '/ path /{print $2}' | sort -u)
    done < <(find "$CONTENTS/Helpers" -type f)

    # ggml's own backend directory scan reads a path baked into
    # libggml.dylib at Homebrew's *build* time (GGML_LIBEXEC, set above) —
    # real on the machine that built it, meaningless on an end user's Mac.
    # Rewriting it to the relative string "." restores the scan, including
    # ggml's own chip-generation scoring across the three bundled CPU
    # variants. Measured 2026-09-03: "." resolves relative to whisper-cli's
    # own location (like @executable_path, not the process's working
    # directory), so nothing needs to set the subprocess's cwd for this to
    # work — confirmed by running the bundled binary from an unrelated
    # directory with the real Homebrew path made inaccessible, which still
    # found the bundled CPU backend. "." fits inside the original string's
    # byte budget with room to spare (NUL-padded), so the file's length
    # and the rest of its Mach-O layout are untouched.
    #
    # Fails loudly rather than silently shipping a whisper-cli that finds
    # no backends at all off this machine: a ggml version bump could
    # change this string, or move it to a different file, without
    # dylibbundler or codesign ever noticing either way.
    GGML_DYLIB="$(ls "$CONTENTS/Helpers/lib/"libggml.*.dylib 2>/dev/null | head -1)"
    if [ -f "$CONTENTS/Helpers/whisper-cli" ] && [ -n "$GGML_DYLIB" ]; then
        log "Patching ggml's compiled-in backend search path"
        if ! python3 - "$GGML_DYLIB" "$GGML_LIBEXEC" <<'PYEOF'
import sys
path, needle_str = sys.argv[1], sys.argv[2]
needle = needle_str.encode()
repl = b"."
data = bytearray(open(path, "rb").read())
i = data.find(needle)
if i == -1:
    sys.exit("needle not found: " + needle_str)
if len(repl) > len(needle):
    sys.exit("replacement longer than original — cannot patch in place")
data[i:i+len(needle)] = repl + b"\x00" * (len(needle) - len(repl))
open(path, "wb").write(data)
PYEOF
        then
            warn "could not patch $GGML_DYLIB's backend search path — whisper-cli would find no compute backend off this machine, so it was not bundled"
            rm -f "$CONTENTS/Helpers/whisper-cli" "$CONTENTS/Helpers/"libggml-*.so
            MISSING+=(whisper-cli)
        else
            codesign --force --sign - "$GGML_DYLIB" >/dev/null 2>&1 || true
        fi
    fi
else
    warn "dylibbundler not installed — bundled tools may fail to find their dylibs."
fi

# exiftool: a Perl script, so it lives under Resources (codesign treats
# anything in Contents/ outside Resources/ as code and refuses to seal the app
# over loose .pm files). Two things make it relocatable:
#   - Homebrew's bin/exiftool hardcodes an absolute Cellar path into @INC and
#     is therefore useless off the build machine; the upstream script under
#     libexec/bin resolves @INC relative to itself instead.
#   - That script follows a symlinked $0 via readlink, so the Helpers symlink
#     below still resolves @INC to Resources/exiftool/lib.
# Only Image/ and File/ are bundled — upstream's own lib set. Homebrew adds
# ~18 MB of optional deps (Alien/FFI/Mozilla/Test) including a nested Mach-O
# IO::Compress::Brotli bundle, which exiftool does not need and which breaks
# codesign as unsigned nested code.
ET_PREFIX="$(brew --prefix exiftool 2>/dev/null || true)"
if [ -n "$ET_PREFIX" ] && [ -f "$ET_PREFIX/libexec/bin/exiftool" ]; then
    ET_DIR="$CONTENTS/Resources/exiftool"
    mkdir -p "$ET_DIR/lib"
    cp -f "$ET_PREFIX/libexec/bin/exiftool" "$ET_DIR/exiftool"
    cp -R "$ET_PREFIX/libexec/lib/perl5/Image" "$ET_PREFIX/libexec/lib/perl5/File" "$ET_DIR/lib/"
    chmod -R u+w "$ET_DIR"
    chmod +x "$ET_DIR/exiftool"
    ln -sf ../Resources/exiftool/exiftool "$CONTENTS/Helpers/exiftool"
else
    MISSING+=(exiftool)
fi

# kid3-cli: on macOS kid3 ships as a Qt GUI cask, and its CLI links
# libkid3-core + Qt via @executable_path/../Frameworks. Mirror just that
# relative layout (~9 MB of the 79 MB app) inside Helpers so the reference
# resolves, then expose it on $PATH with a symlink — dyld resolves the symlink
# before computing @executable_path, which is exactly how Homebrew's own
# /opt/homebrew/bin/kid3-cli shim works.
#
# Contents/PlugIns is NOT optional: kid3 reads and writes no format itself —
# every tag handler is a plugin it loads from ../PlugIns relative to the
# executable's directory, and libtaglibmetadata is the one that owns MP4 ilst
# (and MP3/Ogg/FLAC). Omitting it does not fail: kid3-cli opens the file, finds
# no handler, writes nothing, prints nothing and exits 0 — so every rating and
# tag edit on video/audio silently did not happen, while photos (exiftool) and
# chapters (ffmpeg) kept working. verify-bundle.sh round-trips a real tag for
# exactly this reason; a "runs without dyld errors" check cannot see it.
KID3_APP="${KID3_APP:-/Applications/kid3.app}"
if [ -x "$KID3_APP/Contents/MacOS/kid3-cli" ]; then
    K3="$CONTENTS/Helpers/kid3"
    mkdir -p "$K3/MacOS" "$K3/Frameworks" "$K3/PlugIns"
    cp -f "$KID3_APP/Contents/MacOS/kid3-cli" "$K3/MacOS/kid3-cli"
    for fw in libkid3-core.dylib QtCore.framework QtNetwork.framework QtXml.framework; do
        cp -R "$KID3_APP/Contents/Frameworks/$fw" "$K3/Frameworks/"
    done
    # Only the metadata plugin: the import plugins (acoustid, discogs,
    # musicbrainz, freedb, amazon) and the QML ones pull in Qt frameworks this
    # subset deliberately leaves out, and nothing here reads a tag database.
    if [ -f "$KID3_APP/Contents/PlugIns/libtaglibmetadata.dylib" ]; then
        cp -f "$KID3_APP/Contents/PlugIns/libtaglibmetadata.dylib" "$K3/PlugIns/"
    else
        MISSING+=(kid3-taglib-plugin)
    fi
    chmod -R u+w "$K3"
    ln -sf kid3/MacOS/kid3-cli "$CONTENTS/Helpers/kid3-cli"
else
    MISSING+=(kid3-cli)
fi

if [ ${#MISSING[@]} -gt 0 ]; then
    warn "missing helpers: ${MISSING[*]}"
    for m in "${MISSING[@]}"; do
        [ "$m" = "czkawka_cli" ] && \
            warn "czkawka_cli is fetched automatically, not via brew — see the warning above for why it didn't land"
    done
    warn "install the rest with: brew install ffmpeg exiftool libheif whisper-cpp && brew install --cask kid3"
fi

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
FFMPEG_PREFIX="$(brew --prefix ffmpeg 2>/dev/null)"
collect_license "$FFMPEG_PREFIX/COPYING.GPLv3"     ffmpeg-GPLv3-LICENSE.txt
collect_license "$FFMPEG_PREFIX/COPYING.LGPLv3"    ffmpeg-LGPLv3-LICENSE.txt
collect_license "$FFMPEG_PREFIX/LICENSE.md"        ffmpeg-LICENSE.md
collect_license "$(brew --prefix libheif  2>/dev/null)/COPYING" libheif-LICENSE.txt
collect_license "$(brew --prefix libde265 2>/dev/null)/COPYING" libde265-LICENSE.txt
collect_license "$(brew --prefix x264     2>/dev/null)/COPYING" x264-LICENSE.txt
collect_license "$(brew --prefix x265     2>/dev/null)/COPYING" x265-LICENSE.txt
# exiftool ships its copyright/license statement in README, not a separate file.
collect_license "${ET_PREFIX:-}/README" exiftool-README.txt
collect_license "$(brew --prefix whisper-cpp 2>/dev/null)/LICENSE" whisper-cpp-LICENSE.txt
collect_license "$(brew --prefix ggml        2>/dev/null)/LICENSE" ggml-LICENSE.txt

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
