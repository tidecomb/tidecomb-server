#!/usr/bin/env bash
#
# Run the ffmpeg compatibility suite (internal/ffmpegcompat) against the ffmpeg
# inside a built Tidecomb Server.app.
#
# verify-bundle.sh shows that the bundled tools start. This shows that they still
# do what the server asks of them: smart cut, Encode, HLS, thumbnails, chapters,
# subtitles, waveform and the rest, on generated media. A new ffmpeg, x264 or
# x265 pin is the case it is for.
#
# The suite runs with the app's Helpers first on PATH and only /usr/bin and /bin
# after it, so nothing from Homebrew on the build Mac can stand in for a bundled tool. It then checks that the version the suite recorded is the
# bundled one, and that it ran a real number of cases. COMPAT_SHIPPED makes the
# suite itself fail on a version other than packaging/ffmpeg/ffmpeg.conf's.
#
# Usage: ./packaging/macos/compat-check.sh [path/to/Tidecomb Server.app]
#   COMPAT_HANG_RUNS=n   runs per command in the hang test (default 15)
#   COMPAT_REPORT_OUT=f  keep the per-case report (default dist/macos/compat-report.jsonl)

set -uo pipefail

APP="${1:-dist/macos/Tidecomb Server.app}"
[ -d "$APP" ] || { echo "no such app bundle: $APP" >&2; exit 1; }
APP="$(cd "$APP" && pwd)"
HELPERS="$APP/Contents/Helpers"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
REPORT="${COMPAT_REPORT_OUT:-$ROOT/dist/macos/compat-report.jsonl}"
mkdir -p "$(dirname "$REPORT")"

command -v go >/dev/null || { echo "FAIL: go is not on PATH (the suite is compiled here)" >&2; exit 1; }
[ -x "$HELPERS/ffmpeg" ] && [ -x "$HELPERS/ffprobe" ] || { echo "FAIL: the app has no bundled ffmpeg/ffprobe" >&2; exit 1; }

echo "Running the ffmpeg compatibility suite against $HELPERS"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# Compiled with the normal environment, run with a clean one.
(cd "$ROOT" && go test -c -o "$TMP/compat.test" ./internal/ffmpegcompat) || { echo "FAIL: the suite did not compile" >&2; exit 1; }

rm -f "$REPORT"
env -i PATH="$HELPERS:/usr/bin:/bin" HOME="$TMP" TMPDIR="$TMP" \
    COMPAT_REPORT="$REPORT" COMPAT_SHIPPED=1 COMPAT_HANG_RUNS="${COMPAT_HANG_RUNS:-15}" \
    "$TMP/compat.test" -test.timeout 60m </dev/null
status=$?
if [ $status -ne 0 ]; then
    echo "FAIL: the ffmpeg compatibility suite failed (exit $status); report: $REPORT" >&2
    exit 1
fi

# It passed; make sure it passed against the right ffmpeg and was not all skips.
want="$(env -i PATH="$HELPERS:/usr/bin:/bin" "$HELPERS/ffmpeg" -version </dev/null | head -1 | awk '{print $3}')"
if ! grep -q "\"ffmpeg version $want " "$REPORT"; then
    echo "FAIL: the suite did not record the bundled ffmpeg ($want); it may have used another one" >&2
    exit 1
fi
cases="$(wc -l < "$REPORT" | tr -d ' ')"
if [ "$cases" -lt 150 ]; then
    echo "FAIL: the suite recorded only $cases cases (expected 200 or more): most were skipped" >&2
    exit 1
fi
printf '  \033[1;32mok\033[0m   %s cases against the bundled ffmpeg %s; report: %s\n' "$cases" "$want" "$REPORT"
echo "PASS — the bundled ffmpeg does what the server asks of it."
