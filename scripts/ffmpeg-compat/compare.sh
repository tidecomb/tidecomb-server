#!/usr/bin/env bash
# Run the ffmpeg compatibility suite (internal/ffmpegcompat) against the ffmpeg
# in each of two container images and show what differs. This is how an ffmpeg,
# x264 or x265 bump is reviewed: the OLD image is the one you trust, the NEW one
# the candidate.
#
#   scripts/ffmpeg-compat/compare.sh OLD_IMAGE NEW_IMAGE [ARCH]
#
# The suite is compiled once for linux/ARCH (default: this machine's) and copied
# into throwaway containers, so the images need only ffmpeg/ffprobe, which the
# server image has. Nothing is built or pushed, and each container is removed.
# Exit status: 0 when both runs behave the same, 1 when they differ, 2 on a
# setup problem. A failing test in one image is not a setup problem: it is
# reported, and shows in the diff.
set -euo pipefail

old=${1:?usage: compare.sh OLD_IMAGE NEW_IMAGE [ARCH]}
new=${2:?usage: compare.sh OLD_IMAGE NEW_IMAGE [ARCH]}
arch=${3:-$(go env GOARCH)}
repo=$(cd "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/ffmpeg-compat.XXXXXX")
trap 'rm -rf "$work"' EXIT

CGO_ENABLED=0 GOOS=linux GOARCH=$arch go test -c -o "$work/compat.test" "$repo/internal/ffmpegcompat"

run() { # image label
  local image=$1 label=$2 name="ffmpeg-compat-$$-$2"
  docker create --platform "linux/$arch" --name "$name" --entrypoint /bin/sh "$image" \
    -c 'cd /tmp && COMPAT_REPORT=/tmp/report.jsonl ./compat.test -test.v -test.count=1 > /tmp/test.log 2>&1; echo $? > /tmp/status' >/dev/null
  docker cp "$work/compat.test" "$name:/tmp/compat.test"
  docker start -a "$name" >/dev/null || true
  docker cp "$name:/tmp/report.jsonl" "$work/$label.jsonl" 2>/dev/null || : >"$work/$label.jsonl"
  docker cp "$name:/tmp/test.log" "$work/$label.log" 2>/dev/null || :
  docker cp "$name:/tmp/status" "$work/$label.status" 2>/dev/null || echo 2 >"$work/$label.status"
  docker rm "$name" >/dev/null
}

echo "== $old (old)"; run "$old" old
echo "== $new (new)"; run "$new" new

for l in old new; do
  echo "$l: go test exit $(cat "$work/$l.status"); $(grep -c '^    --- FAIL' "$work/$l.log" 2>/dev/null || true) failing, $(grep -c '^    --- SKIP' "$work/$l.log" 2>/dev/null || true) skipped sources; $(grep -c '"kind":"smartcut"' "$work/$l.jsonl") cuts recorded"
done

# One line per case, minus the toolchain row (its differences are the point of
# the bump, shown separately).
norm() { grep -v '"kind":"toolchain"' "$1" | python3 -c '
import json,sys
for l in sys.stdin:
    d=json.loads(l); print(d["key"], "|", d.get("outcome"), d.get("reason",""), d.get("frames",""), "" if d.get("psnr_floor_ok",True) else "PSNR-LOW")
'; }
echo; echo "-- toolchain"
for l in old new; do grep '"kind":"toolchain"' "$work/$l.jsonl" | python3 -c '
import json,sys
d=json.loads(sys.stdin.read() or "{}"); d.pop("key",None); print("'$l':", json.dumps(d, sort_keys=True))'; done
echo; echo "-- case outcomes that differ (old < > new)"
if diff <(norm "$work/old.jsonl") <(norm "$work/new.jsonl"); then
  echo "none"; rc=0
else
  rc=1
fi
if [ "$(cat "$work/old.status")" != "$(cat "$work/new.status")" ]; then
  echo; echo "-- failures in new only:"; diff <(grep -- '--- FAIL' "$work/old.log" | sort) <(grep -- '--- FAIL' "$work/new.log" | sort) || true
  rc=1
fi
exit $rc
