#!/usr/bin/env bash
# Downloads the Windows build of every bundled tool, verifies its SHA-256 against
# the pin below, and stages it into packaging/windows/tools/<tool>/ (one
# subfolder per tool; see README.md for why). Runs on Linux or macOS: nothing
# here executes a Windows binary.
#
#   packaging/windows/fetch-tools.sh            # fetch + stage everything
#   packaging/windows/fetch-tools.sh --print    # also print the sha256 of every download (to re-pin)
#
# Downloads are cached in .cache/windows-tools/ (gitignored), so a re-run is
# offline and an upgrade re-downloads only the tool whose pin changed.
# To upgrade a tool: change its VER/URL/SHA below, run with --print if you do not
# yet know the new hash, and re-check the layout in its stage_* function.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
CACHE="${TIDECOMB_WIN_CACHE:-$ROOT/.cache/windows-tools}"
TOOLS="$HERE/tools"
PRINT=0
[ "${1:-}" = "--print" ] && PRINT=1

# ---- pins (amd64 only) ------------------------------------------------------
FFMPEG_VER=9.1   # Gyan "full": the quality check needs libvmaf, which "essentials" lacks
FFMPEG_URL="https://github.com/GyanD/codexffmpeg/releases/download/$FFMPEG_VER/ffmpeg-$FFMPEG_VER-full_build.zip"
FFMPEG_SHA=f9a83be8f97b8989a223a15e4af234accd0842bacf7c126af5a3aae759785e48

EXIFTOOL_VER=13.64
EXIFTOOL_URL="https://sourceforge.net/projects/exiftool/files/exiftool-${EXIFTOOL_VER}_64.zip/download"
EXIFTOOL_SHA=72c29c44d1e860eebcaefa71692d979af9858fe9a6d7d791a5e7f1dac77804af

KID3_VER=3.10.2
KID3_URL="https://prdownloads.sourceforge.net/kid3/kid3-$KID3_VER-win32-x64.zip?download"
KID3_SHA=a274a4c28d07ca6405491e3b008dc163cf9fe4194b88a851b3946a6705286ee7

VIPS_VER=8.18.7
VIPS_URL="https://github.com/libvips/build-win64-mxe/releases/download/v$VIPS_VER/vips-dev-x64-all-$VIPS_VER.zip"
VIPS_SHA=78e56ba30c267ba32ff965200534bd5721364cadbead8c4d595e44b58dfeff15

LIBRAW_VER=0.22.3
LIBRAW_URL="https://www.libraw.org/data/LibRaw-$LIBRAW_VER-Win64.zip"
LIBRAW_SHA=4e2213a0b10e32199a30b9114a61376cdb40f94df861262b4a6dca659701276b

# Upstream ships only the plain Windows CLI: no heif_raw_avif variant exists, so
# similarity search silently skips HEIC and CR2 on Windows (see README.md).
CZKAWKA_VER=12.0.2
CZKAWKA_URL="https://github.com/qarmin/czkawka/releases/download/$CZKAWKA_VER/windows_czkawka_cli.exe"
CZKAWKA_SHA=eb7c2009d2dd49cf5202acbd65370caece0a3f819b9515e727cedb1ec088ed1a
# -----------------------------------------------------------------------------

log() { printf '==> %s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

for c in curl unzip; do command -v "$c" >/dev/null || die "$c is required (apt install $c / brew install $c)"; done

sha256() { if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }

# fetch <name> <url> <sha> <cachefile>  -> echoes the cached path
fetch() {
  local name=$1 url=$2 want=$3 file="$CACHE/$4"
  mkdir -p "$CACHE"
  if [ -f "$file" ] && [ "$(sha256 "$file")" = "$want" ]; then
    log "$name: cached"
  else
    log "$name: downloading"
    curl -fsSL --retry 3 -o "$file.part" "$url" || die "$name: download failed ($url)"
    mv "$file.part" "$file"
  fi
  local got; got="$(sha256 "$file")"
  [ "$PRINT" = 1 ] && printf '    %s sha256 %s\n' "$name" "$got"
  [ "$got" = "$want" ] || die "$name: sha256 mismatch (got $got, pinned $want). Upstream changed the file, or the pin is stale; verify, then update the pin."
  FETCHED="$file"
}

# extract <zip> <dest>: fresh temp dir, so a half-extracted tool never lingers
# Windows zips often store read-only directory modes, which would make the
# later rm -rf (here and on the next run) fail, so normalize permissions.
extract() { rm -rf "$2"; mkdir -p "$2"; unzip -q "$1" -d "$2"; chmod -R u+rwX "$2"; }

stage() { [ -d "$TOOLS/$1" ] && chmod -R u+rwX "$TOOLS/$1"; rm -rf "$TOOLS/$1"; mkdir -p "$TOOLS/$1"; }

WORK="$(mktemp -d)"; trap 'chmod -R u+rwX "$WORK" 2>/dev/null; rm -rf "$WORK"' EXIT

# ffmpeg: only ffmpeg.exe + ffprobe.exe (static builds, no DLLs); drop ffplay.
fetch ffmpeg "$FFMPEG_URL" "$FFMPEG_SHA" "ffmpeg-$FFMPEG_VER-full_build.zip"
stage ffmpeg
unzip -q -j "$FETCHED" "ffmpeg-$FFMPEG_VER-full_build/bin/ffmpeg.exe" "ffmpeg-$FFMPEG_VER-full_build/bin/ffprobe.exe" -d "$TOOLS/ffmpeg"

# exiftool: the standalone exe needs its exiftool_files/ (bundled perl) beside it.
fetch exiftool "$EXIFTOOL_URL" "$EXIFTOOL_SHA" "exiftool-${EXIFTOOL_VER}_64.zip"
extract "$FETCHED" "$WORK/exiftool"
stage exiftool
cp "$WORK/exiftool/exiftool-${EXIFTOOL_VER}_64/exiftool(-k).exe" "$TOOLS/exiftool/exiftool.exe"
cp -R "$WORK/exiftool/exiftool-${EXIFTOOL_VER}_64/exiftool_files" "$TOOLS/exiftool/exiftool_files"

# kid3-cli: the whole portable tree (Qt DLLs + plugins/, where the TagLib
# metadata plugin lives; without it kid3-cli runs, exits 0 and writes nothing).
# Drop the GUI exe and the HTML handbooks.
fetch kid3 "$KID3_URL" "$KID3_SHA" "kid3-$KID3_VER-win32-x64.zip"
extract "$FETCHED" "$WORK/kid3"
stage kid3-cli
cp -R "$WORK/kid3/kid3-$KID3_VER-win64/." "$TOOLS/kid3-cli/"
rm -f "$TOOLS/kid3-cli/kid3.exe" "$TOOLS"/kid3-cli/kid3_*.html
[ -f "$TOOLS/kid3-cli/plugins/libtaglibmetadata.dll" ] || die "kid3: TagLib metadata plugin missing from the package; tag writes would silently do nothing"

# vips: the inner bin/ (vips.exe, its DLLs, and vips-modules-*/).
fetch vips "$VIPS_URL" "$VIPS_SHA" "vips-dev-x64-all-$VIPS_VER.zip"
extract "$FETCHED" "$WORK/vips"
stage vips
cp -R "$WORK/vips/vips-dev-${VIPS_VER%.*}/bin/." "$TOOLS/vips/"

# dcraw_emu: the exe plus libraw.dll; the zip also carries LibRaw's source and samples.
fetch libraw "$LIBRAW_URL" "$LIBRAW_SHA" "LibRaw-$LIBRAW_VER-Win64.zip"
extract "$FETCHED" "$WORK/libraw"
stage dcraw_emu
cp "$WORK/libraw/LibRaw-$LIBRAW_VER/bin/dcraw_emu.exe" "$WORK/libraw/LibRaw-$LIBRAW_VER/bin/libraw.dll" "$TOOLS/dcraw_emu/"

# czkawka_cli: a single exe.
fetch czkawka "$CZKAWKA_URL" "$CZKAWKA_SHA" "czkawka_cli-$CZKAWKA_VER.exe"
stage czkawka
cp "$FETCHED" "$TOOLS/czkawka/czkawka_cli.exe"

chmod -R u+rwX "$TOOLS"

# Record what was staged, for the license notice and for debugging a build.
cat > "$TOOLS/VERSIONS.txt" <<EOF
ffmpeg $FFMPEG_VER (Gyan full build)
exiftool $EXIFTOOL_VER
kid3-cli $KID3_VER
libvips $VIPS_VER (build-win64-mxe, "all")
LibRaw $LIBRAW_VER (dcraw_emu)
czkawka_cli $CZKAWKA_VER (plain build: no HEIC/CR2)
EOF

log "staged into $TOOLS"
