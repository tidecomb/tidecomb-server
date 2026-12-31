#!/usr/bin/env bash
# Installs the ffmpeg the container image ships on this Linux machine, in
# /opt/ffmpeg with links in /usr/local/bin, so tests here run against the same
# build. It is compiled by the Dockerfile's ffmpeg stage (needs Docker; several
# minutes the first time). Does nothing when that build is already installed;
# --force builds and installs anyway, for a change the check cannot see, such as
# another libvmaf. Any other ffmpeg on the machine is left alone and comes later
# in PATH.
#
#   task ffmpeg:install          (-- --force)
#
# The folder is fixed: the programs look for their libraries in /opt/ffmpeg/lib.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
DIR=/opt/ffmpeg
force=0
case "${1:-}" in
  "") ;;
  --force) force=1 ;;
  *) echo "usage: install.sh [--force]" >&2; exit 2 ;;
esac
[ "$(uname -s)" = Linux ] || { echo "error: this installs the Linux build" >&2; exit 1; }
# shellcheck source=packaging/ffmpeg/ffmpeg.conf
. "$ROOT/packaging/ffmpeg/ffmpeg.conf"

current() {
  local out flag
  out="$("$DIR/bin/ffmpeg" -version 2>/dev/null)" || return 1
  [ "$(awk 'NR == 1 { print $3 }' <<<"$out")" = "$FFMPEG_VERSION" ] || return 1
  out=" $(sed -n 's/^configuration: //p' <<<"$out") "
  for flag in $FFMPEG_BASE $FFMPEG_LIBS $FFMPEG_LINUX; do
    [[ "$out" == *" $flag "* ]] || return 1
  done
}

if [ "$force" = 0 ] && current; then
  echo "ffmpeg: $DIR is our build of $FFMPEG_VERSION already"
else
  command -v docker >/dev/null || { echo "error: ffmpeg is built in a container and needs Docker" >&2; exit 1; }
  docker info >/dev/null 2>&1 || { echo "error: Docker is not running, or this user may not use it" >&2; exit 1; }
  sudo=sudo
  [ "$(id -u)" != 0 ] || sudo=
  echo "ffmpeg: building $FFMPEG_VERSION (several minutes the first time)"
  work="$(mktemp -d)"
  container=
  trap '[ -z "$container" ] || docker rm "$container" >/dev/null; rm -rf "$work"' EXIT
  docker build --target ffmpeg --iidfile "$work/image" "$ROOT"
  container="$(docker create "$(cat "$work/image")")"
  docker cp -q "$container:/opt/ffmpeg" "$work/ffmpeg"
  $sudo chown -R root:root "$work/ffmpeg"
  $sudo rm -rf "$DIR"
  $sudo mv "$work/ffmpeg" "$DIR"
fi
if [ "$(readlink /usr/local/bin/ffmpeg)" != "$DIR/bin/ffmpeg" ] || [ "$(readlink /usr/local/bin/ffprobe)" != "$DIR/bin/ffprobe" ]; then
  ${sudo-sudo} ln -sf "$DIR/bin/ffmpeg" "$DIR/bin/ffprobe" /usr/local/bin/
fi

# Built on the image's Ubuntu release, against that release's libraries.
if ldd "$DIR/bin/ffmpeg" "$DIR/bin/ffprobe" | grep 'not found'; then
  echo "error: install the packages that hold the libraries above. They are listed in the Dockerfile's" >&2
  echo "runtime stage, under Ubuntu $(sed -n 's/^FROM ubuntu:\([0-9.]*\) AS runtime.*/\1/p' "$ROOT/Dockerfile")'s names; another release may not have them." >&2
  exit 1
fi
"$DIR/bin/ffmpeg" -hide_banner -version | sed -n 1p
found="$(command -v ffmpeg || true)"
[ "$(readlink -f "${found:-/}")" = "$DIR/bin/ffmpeg" ] || echo "warning: PATH finds ${found:-no ffmpeg} first, not $DIR/bin/ffmpeg" >&2
