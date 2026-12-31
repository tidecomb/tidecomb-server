#!/usr/bin/env bash
# Builds ffmpeg.exe and ffprobe.exe for the Windows zip in a container (needs
# Docker) from the sources pinned in sources.json and the shared definition in
# packaging/ffmpeg/ffmpeg.conf, and caches the result. The cache name covers the
# Dockerfile, build.sh, that definition and every pin, so a change to any of them
# builds again. fetch-tools.sh runs this.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
CACHE="${TIDECOMB_WIN_CACHE:-$ROOT/.cache/windows-tools}"

name="$(python3 -I "$HERE/sources.py" ffmpeg-cache-name)"
if [ -f "$CACHE/$name" ]; then
  echo "==> ffmpeg: build cached"
  exit 0
fi
command -v docker >/dev/null || { echo "error: ffmpeg is built in a container and needs Docker (task colima:start on macOS)" >&2; exit 1; }
docker info >/dev/null 2>&1 || { echo "error: Docker is not running (task colima:start on macOS)" >&2; exit 1; }

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/context/src" "$work/out" "$CACHE"
python3 -I "$HERE/sources.py" ffmpeg-inputs "$work/context/src"
cp "$HERE/ffmpeg/Dockerfile" "$HERE/ffmpeg/build.sh" "$ROOT/packaging/ffmpeg/ffmpeg.conf" "$work/context/"
echo "==> ffmpeg: building (once per change of source or recipe)"
docker build --progress=plain --output "type=local,dest=$work/out" "$work/context"
(cd "$work/out" && zip -qr "$work/$name" ffmpeg.exe ffprobe.exe BUILDINFO.txt licenses)
mv "$work/$name" "$CACHE/$name"
echo "==> ffmpeg: built $CACHE/$name"
