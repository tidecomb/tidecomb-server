#!/bin/bash
# Usage: check-image.sh <image> <amd64|arm64> [<version>]
#
# Checks a pushed container image: that it is the architecture and version it
# claims, that it holds no DVD or Blu-ray library, that the licence and source
# notices it must carry are there, and that it starts and its tools work.
#
# <image> is a tag (ghcr.io/.../tidecomb-server:1.2.3) or a digest
# (ghcr.io/.../tidecomb-server@sha256:...). The image workflow runs it on each
# architecture's own runner against the digest it just pushed, untagged, before
# anyone approves the release; it can also be run by hand against a published
# tag. <version> is what the version label must say. Without it, a tag other
# than `latest` is taken as the version, and a digest or `latest` is not
# compared. A tag also gets a check that its `<version>-source` image exists
# (the workflow tags that one only after approval, so a digest is not asked).
#
# Nothing here names a tool's version: the Dockerfile pins those, and its test
# stage runs the tools. The crate notices are compared with this repository's
# scripts/image-sources/crate-licenses, so a bump of czkawka needs no edit here.
#
# Runs against whatever Docker the shell points at. One temporary container with
# no host folders and no published ports; it and its data volume are removed.
img="$1"; arch="$2"; want_version="$3"; name="tc-image-check-$$"; fail=0
[ -n "$img" ] && [ -n "$arch" ] || { echo "usage: $0 <image> <amd64|arm64> [<version>]"; exit 2; }
root=$(cd "$(dirname "$0")/../.." && pwd)
ok() { echo "PASS  $1"; }
no() { echo "FAIL  $1"; fail=1; }
case "$img" in
  ghcr.io/*) docker pull -q --platform "linux/$arch" "$img" >/dev/null || { no "pull $img for $arch"; exit 1; } ;;
esac
# Name the platform every time: a Docker with the containerd image store keeps both,
# and otherwise uses its own, which may not take the flag at all.
inspect() { docker image inspect --platform "linux/$arch" "$@" 2>/dev/null || docker image inspect "$@"; }
got=$(inspect --format '{{.Architecture}}' "$img")
[ "$got" = "$arch" ] && ok "architecture $got" || no "architecture $got, want $arch"

label=$(inspect --format '{{index .Config.Labels "org.opencontainers.image.version"}}' "$img")
case "$img" in
  *@sha256:*) by_digest=1 ;;
  *) by_digest=0; tag="${img##*:}"
     [ -z "$want_version" ] && [ "$tag" != latest ] && want_version="$tag" ;;
esac
if [ -n "$want_version" ]; then
  [ "$label" = "$want_version" ] && ok "version label $label" || no "version label '$label', want $want_version"
else
  ok "version label $label (not compared)"
fi
if [ "$by_digest" = 0 ]; then
  # By the label, so that checking latest finds its release's source.
  docker buildx imagetools inspect "${img%:*}:$label-source" >/dev/null 2>&1 \
    && ok "source image $label-source exists" || no "no source image $label-source"
fi

# No DVD libraries, searched again here on the pushed image, as root. The Dockerfile
# makes the same search when it builds; this one is a second look at the legal point.
docker run --rm --platform "linux/$arch" --network none --user 0 --entrypoint sh "$img" -c '
  dpkg-query -W -f="\${Package}\n" | grep -Eiq "dvd|bluray" && exit 1
  find / -xdev \( -iname "libdvd*" -o -iname "*dvdcss*" -o -iname "libbluray*" \) | grep -q . && exit 1
  find / -xdev -type f \( -name "*.so" -o -name "*.so.*" -o -perm /111 \) -print0 > /tmp/b
  [ "$(tr -cd "\0" < /tmp/b | wc -c)" -gt 500 ] || exit 1
  hits=$(xargs -0 grep -laE "libdvdcss|libdvdread|libdvdnav|libbluray|dvdcss_open|dvdnav_open|DVDOpen" < /tmp/b)
  [ -z "$hits" ] || { echo "$hits"; exit 1; }' && ok "no DVD or Blu-ray libraries found" || no "DVD check"

docker run -d --platform "linux/$arch" --name "$name" -e TIDECOMB_TOKEN=check-only "$img" >/dev/null || { no "start"; exit 1; }
trap 'docker rm -f -v "$name" >/dev/null 2>&1' EXIT
up=0
for i in $(seq 1 60); do
  docker exec "$name" curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1 && { up=1; break; }
  docker exec "$name" sh -c 'sleep 1' || break
done
[ $up = 1 ] && ok "server starts and answers /healthz" || { no "server did not answer"; docker logs "$name" 2>&1 | tail -20; }
inside=$(docker exec "$name" dpkg --print-architecture)
[ "$inside" = "$arch" ] && ok "the container being checked is $inside" || no "the container being checked is $inside, want $arch"

# The crate folders this repository adds (scripts/image-sources/crate-licenses), by name and version.
crates=$(ls "$root/scripts/image-sources/crate-licenses" | tr '\n' ' ')
docker exec -i -e CRATES="$crates" "$name" sh <<'IN' || fail=1
bad=0; export HOME=/tmp; mkdir -p /tmp/check && cd /tmp/check || exit 1
ok() { echo "PASS  $1"; }
no() { echo "FAIL  $1"; bad=1; }
for f in /opt/kid3/share/doc/kid3-source/SOURCE.txt /opt/ffmpeg/share/doc/ffmpeg-source/SOURCE.txt \
         /usr/share/doc/tidecomb/SOURCE.txt /usr/share/doc/exiftool/SOURCE.txt /usr/share/doc/czkawka-cli/crates/CRATES.tsv; do
  test -s "$f" && ok "present: $f" || no "missing: $f"
done
# czkawka's crate notices. Nothing in the build fails on a gap, so this is the check.
cz=/usr/share/doc/czkawka-cli/crates
want=$(echo $CRATES | wc -w); have=$(ls $cz/*/added/ORIGIN.txt 2>/dev/null | wc -l); missing=""
for c in $CRATES; do test -s "$cz/$c/added/ORIGIN.txt" || missing="$missing $c"; done
[ -z "$missing" ] && [ "$have" -eq "$want" ] \
  && ok "the $want crate folders this repository adds are in the image, and no others" \
  || no "added crate folders: want $want, image has $have; missing:${missing:- none}"
# Every file CRATES.tsv names is there, and no crate is left with neither kind.
tab=$(printf '\t'); rows=0; gaps=""
while IFS="$tab" read -r crate version license shipped added; do
  case "$version" in [0-9]*) ;; *) continue ;; esac
  rows=$((rows + 1)); d="$cz/$crate-$version"
  [ "$shipped" = none ] && [ "${added:--}" = - ] && gaps="$gaps $crate-$version"
  if [ "$shipped" != none ]; then
    for f in $(echo "$shipped" | tr -d ',' ); do test -f "$d/$(echo "$f" | tr / _)" || gaps="$gaps $crate-$version:$f"; done
  fi
  if [ -n "$added" ] && [ "$added" != - ]; then
    for f in $(echo "$added" | tr -d ','); do test -s "$d/added/$f" || gaps="$gaps $crate-$version:added/$f"; done
  fi
done < "$cz/CRATES.tsv"
[ $rows -gt 500 ] && [ -z "$gaps" ] && ok "CRATES.tsv: $rows crates, each with the files it names" || no "CRATES.tsv ($rows rows):$gaps"
# The tools run and write what the server asks of them.
ffmpeg -version | head -1 | grep -q '^ffmpeg version ' && ok "ffmpeg runs" || no "ffmpeg does not run"
ffmpeg -v error -f lavfi -i testsrc=size=64x64:rate=10:duration=1 -c:v libx264 -pix_fmt yuv420p c.mkv
ffmpeg -v error -f lavfi -i testsrc=size=64x64:rate=10:duration=1 -c:v libvpx-vp9 c.webm
ffmpeg -v error -f lavfi -i testsrc=size=64x64:rate=10:duration=1 -c:v libx264 -pix_fmt yuv420p c.mp4
ffmpeg -v error -f lavfi -i sine=duration=1 -metadata artist=Someone m.mp3
for f in c.mkv c.webm c.mp4 m.mp3; do
  out=$(kid3-cli -c 'set title "Café Probe"' -c 'set rating 80' "$f" 2>&1)
  if [ -z "$out" ] && [ "$(kid3-cli -c 'get title' "$f")" = "Café Probe" ] && [ "$(kid3-cli -c 'get rating' "$f")" = 80 ] &&
     [ "$(ffprobe -v error -show_entries format_tags=title -of default=nw=1:nk=1 "$f")" = "Café Probe" ] &&
     ffmpeg -v error -i "$f" -f null - ; then ok "title and rating: $f"; else no "title and rating: $f ${out}"; fi
done
[ "$(ffprobe -v error -show_entries format_tags=artist -of default=nw=1:nk=1 m.mp3)" = Someone ] && ok "mp3 keeps an existing tag" || no "mp3 lost a tag"
exit $bad
IN
[ $fail = 0 ] && echo "RESULT: all checks passed ($img, $arch)" || echo "RESULT: FAILED ($img, $arch)"
exit $fail
