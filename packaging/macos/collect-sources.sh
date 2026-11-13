#!/usr/bin/env bash
#
# Assemble the "corresponding source" manifest that ships alongside the DMG.
#
# Distributing GPL/LGPL binaries obliges us to make their source available.
# Of the routes the licenses allow we take GPLv2 section 3(a) / GPLv3 section
# 6(a): accompany the binary with the source — but "accompany" doesn't mean
# "re-host a copy ourselves". Every copyleft component here is an *unmodified*
# upstream release built by Homebrew (or, for kid3, by the kid3 project's own
# cask), so the Homebrew formula/cask already names the exact upstream URL and
# checksum it built from — that recipe file *is* "the scripts used to control
# compilation" the license asks for, and the upstream URL it names is already
# a stable, public, checksummed place to get the source. Re-downloading and
# re-packaging tens of megabytes of tarballs we would just be forwarding
# unmodified adds nothing but archive size (this used to run ~64 MB; a build
# recipe is a few KB). Point at the source instead of shipping a copy of it.
#
# This is a deliberate change from the 2026-07-30 design, made 2026-08-21
# alongside dropping the custom LGPL-only ffmpeg/libheif builds (see
# build-dmg.sh and TC-0003) — with
# nothing built from patched or reconfigured source any more, every bundled
# copyleft component is in the same "redistributed, unmodified" category, so
# one manifest covers all of them instead of splitting "built by us" out.
#
# exiftool needs no entry: it is a Perl script, shipped in readable source
# form inside the app at Contents/Resources/exiftool.
#
# Usage: ./packaging/macos/collect-sources.sh   [ or: task macos:sources ]

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
OUT="$ROOT/dist/macos/sources"

log()  { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m warn:\033[0m %s\n' "$*" >&2; }

rm -rf "$OUT"; mkdir -p "$OUT/homebrew-recipes"

# Every formula/cask actually bundled that carries a copyleft obligation —
# either the tool itself (kid3-cli) or a library it links (ffmpeg's
# libx264/libx265, libheif's libde265 and its own optional libx265). Qt is
# handled separately below: it isn't a standalone Homebrew install here, only
# frameworks inside the kid3 cask, so `brew cat` has no local recipe for it.
FORMULAS=(ffmpeg x264 x265 libheif libde265)
CASKS=(kid3)
KID3_APP="${KID3_APP:-/Applications/kid3.app}"

manifest_row() {  # $1 = formula/cask name, $2 = kind ("formula"|"cask")
    local name="$1" kind="$2" version url
    if [ "$kind" = "cask" ]; then
        version="$(brew list --cask --versions "$name" 2>/dev/null | awk '{print $2}')"
    else
        version="$(brew list --versions "$name" 2>/dev/null | awk '{print $2}')"
    fi
    [ -n "$version" ] || { warn "$name is not installed — not in this build, skipping"; return; }
    url="$(brew_recipe_url "$name" "$kind")"
    printf '  %-10s %-14s %s\n' "$name" "$version" "${url:-see homebrew-recipes/$name.rb}"
}

# The recipe file itself names the exact upstream tarball URL + checksum
# (and any patches); this just surfaces the project homepage for a human
# who wants the quick link instead of reading the .rb.
brew_recipe_url() {  # $1 = formula/cask name, $2 = kind
    if [ "$2" = "cask" ]; then
        brew info --cask "$1" 2>/dev/null | sed -n 's/^https:/https:/p' | head -1
    else
        brew info "$1" 2>/dev/null | sed -n 's/^From: //p' | head -1
    fi
}

log "Collecting Homebrew recipes (records upstream URL + checksum + patches)"
for f in "${FORMULAS[@]}"; do
    brew cat "$f" > "$OUT/homebrew-recipes/$f.rb" 2>/dev/null \
        || warn "no local formula for $f — is it installed? (brew cat needs it in the tap)"
done
for c in "${CASKS[@]}"; do
    brew cat --cask "$c" > "$OUT/homebrew-recipes/$c-cask.rb" 2>/dev/null \
        || warn "no local cask for $c"
done
find "$OUT/homebrew-recipes" -size 0 -delete 2>/dev/null || true

log "Writing manifest"
{
cat <<'HEADER'
Corresponding source for Tidecomb's bundled third-party components.

This accompanies the Tidecomb DMG to satisfy the source-availability
requirement of the GPL and LGPL (GPLv2 section 3(a) / GPLv3 section 6(a)).
Every copyleft component the app bundles is an UNMODIFIED upstream release
built by Homebrew (or, for kid3, by the kid3 project's own macOS cask) — none
of it is patched or reconfigured by this project. So rather than re-hosting a
copy of source we would just be forwarding unchanged, this manifest points at
where it already lives:

  - homebrew-recipes/*.rb is each component's exact build recipe as installed
    on the machine that built this DMG — the formula/cask names the upstream
    source URL, its checksum, and any patches Homebrew applies. This IS "the
    scripts used to control compilation" the license asks for.
  - The version/homepage table below is the quick-reference index; the .rb
    file is the authoritative record for any one component.

BUNDLED COPYLEFT COMPONENTS (version as built, homepage)
HEADER
for f in "${FORMULAS[@]}"; do manifest_row "$f" formula; done
for c in "${CASKS[@]}"; do manifest_row "$c" cask; done
# Qt (QtCore/QtNetwork/QtXml) ships only as frameworks inside the kid3 cask —
# no separate Homebrew formula install to `brew cat` here — so read the
# version straight off the bundled framework and point at Qt's own archive.
# CFBundleVersion, not the Short one — Qt's framework reports "6.11" for the
# latter but the full "6.11.1" (needed to build the download.qt.io path) only
# in CFBundleVersion.
qt_version="$(/usr/libexec/PlistBuddy -c 'Print :CFBundleVersion' \
    "$KID3_APP/Contents/Frameworks/QtCore.framework/Resources/Info.plist" 2>/dev/null || true)"
if [ -n "$qt_version" ]; then
    printf '  %-10s %-14s %s\n' qtbase "$qt_version" \
        "https://download.qt.io/archive/qt/${qt_version%.*}/$qt_version/submodules/qtbase-everywhere-src-$qt_version.tar.xz"
else
    warn "kid3.app not found at $KID3_APP — can't read the bundled Qt version"
fi
cat <<'FOOTER'

SHIPPED AS SOURCE ALREADY
  exiftool             Artistic or GPL-1+
  A Perl script; the app ships it in readable source form at
  Contents/Resources/exiftool inside Tidecomb Server.app.

NOT COPYLEFT — no source obligation, included here only for completeness of
the recipe list: dav1d, libaom, libjpeg-turbo, libpng, libtiff, libwebp,
libsharpyuv, brotli, and ffmpeg's other permissively-licensed codec libraries.

Qt is dynamically linked and may be replaced by substituting the frameworks in
Contents/Helpers/kid3/Frameworks, as LGPL-3 requires.

The exact tool versions bundled in a running server, each linked to its
upstream source, are also listed on that server's Settings > Server page.
FOOTER
} > "$OUT/README.txt"

log "Done: $OUT"
( cd "$OUT" && find . -type f | sed 's/^/    /' )
du -sh "$OUT" | awk '{print "    total: "$1}'
