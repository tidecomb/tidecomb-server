#!/usr/bin/env bash
# Builds the portable Windows zip (tidecomb.exe + bundled tools) from Linux or
# macOS: tidecomb is pure Go (CGO off), so it cross-compiles with GOOS=windows,
# and the bundled tools are prebuilt Windows binaries staged by fetch-tools.sh.
# Nothing here runs a Windows binary; verify.sh checks the result statically and
# verify-bundle.ps1 (on a real Windows machine) checks that the tools run.
#
#   task windows:zip                       # normally
#   VERSION=0.1.0 packaging/windows/build-zip.sh
#
# TIDECOMB_EXE=<tidecomb.exe> packages that program instead of compiling one: to
# change the notices of a release without changing the program in it.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
cd "$ROOT"

ARCH="${ARCH:-amd64}"
[ "$ARCH" = amd64 ] || { echo "error: only ARCH=amd64 is supported (the bundled tools are x64 builds)" >&2; exit 1; }
VERSION="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || true)}"
VERSION="${VERSION:-0.0.0-dev}"

OUT="$ROOT/dist/windows"
NAME="tidecomb-$VERSION-windows-$ARCH"
STAGE="$OUT/$NAME"
log() { printf '==> %s\n' "$*"; }

[ -n "${TIDECOMB_EXE:-}" ] || [ -n "$(ls -A web/dist 2>/dev/null | grep -v '^.gitkeep$' || true)" ] ||
  echo "warning: web/dist is empty; run 'task build:web' first so the dashboard is embedded." >&2

[ -d "$HERE/tools/ffmpeg" ] || { echo "error: packaging/windows/tools/ is not staged; run 'task windows:deps' first" >&2; exit 1; }

chmod -R u+rwX "$STAGE" 2>/dev/null || true
rm -rf "$STAGE"
mkdir -p "$STAGE/bin"
if [ -n "${TIDECOMB_EXE:-}" ]; then
  log "Packaging $TIDECOMB_EXE as tidecomb.exe (version $VERSION)"
  cp "$TIDECOMB_EXE" "$STAGE/tidecomb.exe"
else
  log "Building tidecomb for windows/$ARCH (version $VERSION)"
  CGO_ENABLED=0 GOOS=windows GOARCH="$ARCH" go build -trimpath -o "$STAGE/tidecomb.exe" ./cmd/tidecomb
fi

# Each tool keeps its own bin/<tool>/ folder: several carry their own copies of
# common runtime DLLs (kid3-cli and czkawka_cli both ship a libstdc++-6.dll, from
# different MinGW builds) and Windows resolves DLLs from the exe's own directory
# first. start.bat adds every bin\<tool>\ to PATH so tidecomb finds them by name.
log "Staging bundled tools into bin/<tool>/"
for d in "$HERE"/tools/*/; do cp -R "$d" "$STAGE/bin/$(basename "$d")"; done
cp "$HERE/tools/VERSIONS.txt" "$STAGE/bin/VERSIONS.txt"

# Batch files and text must be CRLF for cmd.exe and Notepad, whatever the
# checkout's line endings are. Stripping first keeps this idempotent.
for f in start.bat cleanup.bat README-windows.txt NOTICE.txt; do
  sed -e 's/\r$//' -e 's/$/\r/' "$HERE/$f" > "$STAGE/$f"
done
mkdir -p "$STAGE/licenses"
for f in "$HERE"/licenses/*.txt; do
  sed -e 's/\r$//' -e 's/$/\r/' "$f" > "$STAGE/licenses/$(basename "$f")"
done

log "Zipping"
ZIP="$OUT/$NAME.zip"
find "$OUT" -maxdepth 1 -name "tidecomb-*-windows-$ARCH.zip" ! -name "$NAME.zip" -delete
rm -f "$ZIP"
# -X: no extra file attributes; -9: the tools are mostly already-compressed DLLs and exes.
(cd "$OUT" && zip -q -r -X -9 "$NAME.zip" "$NAME")
chmod -R u+rwX "$STAGE"
rm -rf "$STAGE"

log "Done: $ZIP ($(du -h "$ZIP" | cut -f1))"
echo "Not yet run on Windows: copy it to the test laptop and run verify-bundle.ps1 (see packaging/windows/README.md)." >&2
