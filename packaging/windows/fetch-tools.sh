#!/usr/bin/env bash
# Downloads the Windows build of every bundled tool, verifies its SHA-256 against
# the pin below, and stages it into packaging/windows/tools/<tool>/ (one
# subfolder per tool; see README.md for why). ffmpeg and dcraw_emu are built from
# source instead (ffmpeg needs Docker). Runs on Linux or macOS: nothing here
# executes a Windows binary.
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
# ffmpeg is built by build-ffmpeg.sh, not downloaded, so that we choose what is in
# it (TC-0207). Its version is every platform's: packaging/ffmpeg/ffmpeg.conf.
. "$ROOT/packaging/ffmpeg/ffmpeg.conf"

EXIFTOOL_VER=13.68
EXIFTOOL_URL="https://sourceforge.net/projects/exiftool/files/exiftool-${EXIFTOOL_VER}_64.zip/download"
EXIFTOOL_SHA=5a8826d52ecbf52147ad97326b00b35e00168b83fa068931f11be3984295b7bf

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
    curl -fsSL --retry 6 --retry-all-errors --connect-timeout 30 -o "$file.part" "$url" || die "$name: download failed ($url)"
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

# ffmpeg: ffmpeg.exe + ffprobe.exe (static, no DLLs), their licenses and the
# record of the build.
TIDECOMB_WIN_CACHE="$CACHE" "$HERE/build-ffmpeg.sh" || die "ffmpeg: build failed"
stage ffmpeg
unzip -q "$CACHE/$(python3 -I "$HERE/sources.py" ffmpeg-cache-name)" -d "$TOOLS/ffmpeg"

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

# dcraw_emu: built from the pinned LibRaw source (the zip carries the full tree)
# with MinGW-w64, fully static. LibRaw's prebuilt Windows binary needs the MSVC
# runtime (VCRUNTIME140/MSVCP140), which we would otherwise have to redistribute
# or make users install. The MinGW build imports only Windows system DLLs. The
# result is cached by LibRaw version, so this compiles once per upgrade.
# OpenMP, zlib (deflate-compressed DNG only) and LCMS are off: CR2 needs none.
fetch libraw "$LIBRAW_URL" "$LIBRAW_SHA" "LibRaw-$LIBRAW_VER-Win64.zip"
DCRAW="$CACHE/dcraw_emu-$LIBRAW_VER-mingw64.exe"
if [ ! -f "$DCRAW" ]; then
  # Debian/Ubuntu's default MinGW uses Windows threads; the -posix variant matches
  # Homebrew's (and what upstream expects). Use it when present.
  CC=x86_64-w64-mingw32-gcc; CXX=x86_64-w64-mingw32-g++
  command -v "$CC-posix" >/dev/null && command -v "$CXX-posix" >/dev/null && { CC="$CC-posix"; CXX="$CXX-posix"; }
  command -v "$CXX" >/dev/null || die "dcraw_emu is built from source and needs MinGW-w64 (apt install g++-mingw-w64-x86-64 / brew install mingw-w64)"
  log "libraw: building dcraw_emu with MinGW (one-time per version)"
  extract "$FETCHED" "$WORK/libraw"
  ( cd "$WORK/libraw/LibRaw-$LIBRAW_VER"
    chmod +x configure config.guess config.sub install-sh missing compile depcomp ltmain.sh
    ./configure --host=x86_64-w64-mingw32 CC="$CC" CXX="$CXX" --disable-shared --enable-static --enable-examples \
      --disable-openmp --disable-zlib --disable-lcms >configure.log 2>&1 || { cat configure.log >&2; exit 1; }
    # Build only the static library and dcraw_emu's object file, not `make all`:
    # the other example programs are linked with gcc, which does not pull in the C++
    # runtime on every MinGW (Debian/Ubuntu fail with undefined __cxa_* references).
    # We link the one program we need ourselves, with g++ and fully static, which
    # also avoids libtool's libstdc++-6.dll import library.
    make -j"$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 2)" lib/libraw.la samples/bin_dcraw_emu-dcraw_emu.o >make.log 2>&1 || { tail -30 make.log >&2; exit 1; }
    "$CXX" -O2 -static -o dcraw_emu.exe samples/bin_dcraw_emu-dcraw_emu.o lib/.libs/libraw.a -lws2_32
    x86_64-w64-mingw32-strip dcraw_emu.exe
    cp dcraw_emu.exe "$DCRAW.part" )
  mv "$DCRAW.part" "$DCRAW"
else
  log "libraw: dcraw_emu cached"
fi
stage dcraw_emu
cp "$DCRAW" "$TOOLS/dcraw_emu/dcraw_emu.exe"

# czkawka_cli: a single exe.
fetch czkawka "$CZKAWKA_URL" "$CZKAWKA_SHA" "czkawka_cli-$CZKAWKA_VER.exe"
stage czkawka
cp "$FETCHED" "$TOOLS/czkawka/czkawka_cli.exe"

chmod -R u+rwX "$TOOLS"

# Record what was staged, for the license notice and for debugging a build.
cat > "$TOOLS/VERSIONS.txt" <<EOF
ffmpeg $FFMPEG_VERSION (built from source, packaging/windows/ffmpeg)
exiftool $EXIFTOOL_VER
kid3-cli $KID3_VER
libvips $VIPS_VER (build-win64-mxe, "all")
LibRaw $LIBRAW_VER (dcraw_emu, built with MinGW-w64, static)
czkawka_cli $CZKAWKA_VER (plain build: no HEIC/CR2)
EOF

log "staged into $TOOLS"
