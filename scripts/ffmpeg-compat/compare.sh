#!/usr/bin/env bash
# Run the ffmpeg compatibility suite (internal/ffmpegcompat) against the ffmpeg
# in each of two container images and show what differs. This is how an ffmpeg,
# x264 or x265 bump is reviewed: the OLD image is the one you trust, the NEW one
# the candidate.
#
#   scripts/ffmpeg-compat/compare.sh OLD_IMAGE NEW_IMAGE [ARCH]
#
# An image may be "local": the suite then runs on this machine with its own
# ffmpeg, which is how macOS is compared with a container. Set REPORT_DIR to keep
# the two reports (old.jsonl, new.jsonl) for diff-reports.sh.
#
# COMPAT_HANG_RUNS (runs per command in the hang test) and COMPAT_RUN (a -run
# pattern, to run only some tests) are passed through.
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
if [ "$old" = local ] || [ "$new" = local ]; then
  (cd "$repo" && go test -c -o "$work/local.test" ./internal/ffmpegcompat)
fi

run() { # image label
  local image=$1 label=$2 name="ffmpeg-compat-$$-$2"
  if [ "$image" = local ]; then
    (cd "$work" && COMPAT_REPORT="$work/$label.jsonl" ./local.test -test.v -test.count=1 -test.timeout 120m ${COMPAT_RUN:+-test.run "$COMPAT_RUN"} >"$work/$label.log" 2>&1; echo $? >"$work/$label.status") || true
    return
  fi
  docker create --platform "linux/$arch" --name "$name" -e COMPAT_HANG_RUNS="${COMPAT_HANG_RUNS:-}" -e COMPAT_RUN="${COMPAT_RUN:-}" --entrypoint /bin/sh "$image" \
    -c 'cd /tmp && COMPAT_REPORT=/tmp/report.jsonl ./compat.test -test.v -test.count=1 -test.timeout 120m ${COMPAT_RUN:+-test.run "$COMPAT_RUN"} > /tmp/test.log 2>&1; echo $? > /tmp/status' >/dev/null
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
  echo "$l: go test exit $(cat "$work/$l.status"); $(grep -c '^    --- FAIL' "$work/$l.log" 2>/dev/null || true) failing, $(grep -c '^    --- SKIP' "$work/$l.log" 2>/dev/null || true) skipped sources; $(grep -vc '"kind":"toolchain"' "$work/$l.jsonl") cases recorded"
done

if [ -n "${REPORT_DIR:-}" ]; then
  mkdir -p "$REPORT_DIR"; cp "$work/old.jsonl" "$work/new.jsonl" "$REPORT_DIR/"
fi
echo
rc=0
"$(dirname "$0")/diff-reports.sh" "$work/old.jsonl" "$work/new.jsonl" old new || rc=1
if [ "$(cat "$work/old.status")" != "$(cat "$work/new.status")" ]; then
  echo; echo "-- failing cases that differ:"
  diff <(grep -- '--- FAIL' "$work/old.log" | sort) <(grep -- '--- FAIL' "$work/new.log" | sort) || true
  rc=1
fi
exit $rc
