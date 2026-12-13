#!/usr/bin/env bash
# Static check of a built Windows zip, runnable on Linux or macOS: every expected
# file is present and is a 64-bit x86 Windows executable. It cannot tell whether a
# tool *runs* (missing DLL, absent runtime) or works; that is verify-bundle.ps1 on
# a real Windows machine, plus the manual checklist in README.md.
#
#   packaging/windows/verify.sh [zip]     # default: the newest zip in dist/windows/
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
ZIP="${1:-$(ls -t "$ROOT"/dist/windows/*.zip 2>/dev/null | head -1 || true)}"
[ -f "$ZIP" ] || { echo "error: no zip found; run 'task windows:zip' first, or pass a path" >&2; exit 1; }
command -v file >/dev/null || { echo "error: file(1) is required" >&2; exit 1; }

TMP="$(mktemp -d)"; trap 'chmod -R u+rwX "$TMP" 2>/dev/null; rm -rf "$TMP"' EXIT
unzip -q "$ZIP" -d "$TMP"
S="$(echo "$TMP"/*/)"
fail=0

check() { # <path relative to the zip's top folder>
  local p="$S$1"
  if [ ! -f "$p" ]; then echo "MISSING  $1"; fail=1; return; fi
  # PE32+ = 64-bit; "x86-64" = AMD64. Anything else (32-bit, ARM) would not load beside the x64 tools.
  if file -b "$p" | grep -q 'PE32+ .*x86-64'; then echo "ok       $1"; else echo "WRONG    $1: $(file -b "$p")"; fail=1; fi
}

check tidecomb.exe
check bin/ffmpeg/ffmpeg.exe
check bin/ffmpeg/ffprobe.exe
check bin/exiftool/exiftool.exe
check bin/kid3-cli/kid3-cli.exe
check bin/vips/vips.exe
check bin/dcraw_emu/dcraw_emu.exe
check bin/czkawka/czkawka_cli.exe

# Things that make a tool load-and-do-nothing rather than fail loudly.
for p in bin/kid3-cli/plugins/libtaglibmetadata.dll bin/exiftool/exiftool_files/perl.exe start.bat cleanup.bat; do
  if [ -f "$S$p" ]; then echo "ok       $p"; else echo "MISSING  $p"; fail=1; fi
done
# dcraw_emu is built static so it needs no runtime DLLs beside it; a stray import
# of the MSVC or MinGW C++ runtime would mean the zip needs a redistributable.
if command -v x86_64-w64-mingw32-objdump >/dev/null; then
  if x86_64-w64-mingw32-objdump -p "$S"bin/dcraw_emu/dcraw_emu.exe | grep -i -E 'DLL Name: (vcruntime|msvcp|libstdc|libgcc|libwinpthread)'; then
    echo "DEPENDS  dcraw_emu.exe imports a runtime DLL that is not bundled"; fail=1
  else echo "ok       dcraw_emu.exe imports only system DLLs"; fi
fi
# No DVD or Blu-ray library ships in anything of ours, whether as a file or code
# built into a program (TC-0207). A renamed, stripped copy would get past this.
while IFS= read -r -d '' p; do
  if LC_ALL=C grep -q -a -i -E 'libdvd|dvdcss|dvdread|dvdnav|libbluray|libaacs|libbdplus|dvdcpxm' "$p"; then
    echo "DVD CODE ${p#"$S"}"; fail=1
  fi
done < <(find "$S" -type f \( -iname '*.exe' -o -iname '*.dll' -o -iname '*.pyd' \) -print0)
# CRLF on batch files (cmd.exe mis-parses labels in LF-only files).
for p in start.bat cleanup.bat; do
  grep -q $'\r' "$S$p" 2>/dev/null || { echo "NOT CRLF $p"; fail=1; }
done

[ "$fail" = 0 ] || { echo "FAILED: $ZIP"; exit 1; }
echo "Static checks passed: $ZIP"
echo "Next: run verify-bundle.ps1 on the Windows laptop, then the manual checklist in packaging/windows/README.md."
