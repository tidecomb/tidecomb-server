#!/usr/bin/env bash
#
# Verify that a built Tidecomb Server.app is genuinely self-contained.
#
# The failure mode this exists to catch: the bundle works perfectly on the
# build machine because Homebrew is installed, and breaks on every other Mac.
# A valid code signature does NOT imply that — the 2026-08-06 build signed
# cleanly while libheif could not load libde265 at all.
#
# Usage: ./packaging/macos/verify-bundle.sh [path/to/Tidecomb Server.app]

set -uo pipefail

APP="${1:-dist/macos/Tidecomb Server.app}"
[ -d "$APP" ] || { echo "no such app bundle: $APP" >&2; exit 1; }
APP="$(cd "$APP" && pwd)"
HELPERS="$APP/Contents/Helpers"

fail=0
pass() { printf '  \033[1;32mok\033[0m   %s\n' "$*"; }
bad()  { printf '  \033[1;31mFAIL\033[0m %s\n' "$*"; fail=1; }

echo "Verifying $APP"

# 1. No Mach-O may reference Homebrew: those paths do not exist on a user's Mac.
echo "== Homebrew independence =="
leaks=0
while IFS= read -r f; do
    file "$f" 2>/dev/null | grep -q 'Mach-O' || continue
    if otool -L "$f" 2>/dev/null | tail -n +2 | awk '{print $1}' | grep -q '^/opt/homebrew\|^/usr/local/Cellar'; then
        bad "references Homebrew: ${f#$APP/}"; leaks=1
    fi
done < <(find "$APP/Contents" -type f)
[ $leaks -eq 0 ] && pass "no Mach-O references Homebrew"
if grep -rqs '/opt/homebrew' "$APP/Contents/Resources/exiftool/exiftool"; then
    bad "exiftool script hardcodes a Homebrew path"
else
    pass "exiftool script has no hardcoded Homebrew path"
fi

# 2. dyld rejects a library carrying the same LC_RPATH twice, and dylibbundler
#    produces exactly that for any lib that shipped with multiple rpaths.
echo "== duplicate LC_RPATH =="
dups=0
while IFS= read -r f; do
    file "$f" 2>/dev/null | grep -q 'Mach-O' || continue
    d=$(otool -l "$f" 2>/dev/null | grep -A2 LC_RPATH | awk '/ path /{print $2}' | sort | uniq -d)
    [ -n "$d" ] && { bad "duplicate LC_RPATH in ${f#$APP/}: $d"; dups=1; }
done < <(find "$APP/Contents" -type f)
[ $dups -eq 0 ] && pass "no duplicate LC_RPATH entries"

# 3. Every helper must load its libraries with Homebrew absent from PATH.
#    Exit status is the wrong signal here — several of these tools exit
#    non-zero on a bare usage message. What matters is whether dyld could
#    assemble the process at all, so look for its diagnostics instead.
#    stdin is redirected from /dev/null: kid3-cli treats an unrecognized
#    `-version` as no command and then drops into its interactive prompt
#    reading stdin, which hangs this loop forever on a terminal. The EOF
#    makes it (and any future tool that reads stdin) exit at once.
echo "== helpers run without Homebrew on PATH =="
TMP="$(mktemp -d)"
for tool in ffmpeg ffprobe exiftool kid3-cli heif-convert heif-thumbnailer; do
    [ -e "$HELPERS/$tool" ] || { bad "$tool is not bundled"; continue; }
    out="$(env -i PATH="$HELPERS:/usr/bin:/bin" HOME="$TMP" "$tool" -version </dev/null 2>&1)"
    case "$out" in
        *"Library not loaded"*|*"dyld["*|*"image not found"*)
            bad "$tool: $(printf '%s' "$out" | grep -m1 -o 'Library not loaded.*\|dyld\[.*')" ;;
        "") bad "$tool produced no output at all" ;;
        *)  pass "$tool" ;;
    esac
done
# czkawka_cli takes a double-dash --version, unlike the tools above.
if [ -e "$HELPERS/czkawka_cli" ]; then
    out="$(env -i PATH="$HELPERS:/usr/bin:/bin" HOME="$TMP" czkawka_cli --version </dev/null 2>&1)"
    case "$out" in
        *"Library not loaded"*|*"dyld["*|*"image not found"*)
            bad "czkawka_cli: $(printf '%s' "$out" | grep -m1 -o 'Library not loaded.*\|dyld\[.*')" ;;
        "") bad "czkawka_cli produced no output at all" ;;
        *)  pass "czkawka_cli" ;;
    esac
else
    bad "czkawka_cli is not bundled"
fi
rm -rf "$TMP"

# 3b. kid3-cli loading is not the same as kid3-cli working. Every tag handler
#     is a plugin loaded from Helpers/kid3/PlugIns; with none there, kid3-cli
#     starts fine, dyld is happy, the signature is valid — and it then writes
#     nothing, prints nothing and exits 0, so ratings and tags on video/audio
#     silently do not save (photos and chapters keep working, which is what
#     makes it look like a per-library bug). Only a round-trip catches that,
#     so synthesize a file, write a tag with the bundled tools, and read it
#     back — the same functional assertion the Dockerfile makes for x265.
echo "== kid3-cli round-trips a tag =="
TMP="$(mktemp -d)"
if [ ! -e "$HELPERS/kid3-cli" ] || [ ! -x "$HELPERS/ffmpeg" ]; then
    bad "cannot round-trip a tag: kid3-cli or ffmpeg is not bundled"
elif ! env -i PATH="$HELPERS:/usr/bin:/bin" HOME="$TMP" \
        ffmpeg -hide_banner -loglevel error -f lavfi -i sine=duration=1 \
        -c:a aac -y "$TMP/probe.m4a" </dev/null 2>&1; then
    bad "cannot round-trip a tag: bundled ffmpeg could not synthesize a test file"
else
    env -i PATH="$HELPERS:/usr/bin:/bin" HOME="$TMP" kid3-cli \
        -c 'set title "tc-selftest"' -c 'set rating 80' -c save \
        "$TMP/probe.m4a" </dev/null >/dev/null 2>&1
    back="$(env -i PATH="$HELPERS:/usr/bin:/bin" HOME="$TMP" kid3-cli \
        -c get "$TMP/probe.m4a" </dev/null 2>&1)"
    hint="no metadata plugin in Helpers/kid3/PlugIns?"
    roundtrip=1
    case "$back" in *tc-selftest*) ;;
        *) bad "kid3-cli wrote no title back ($hint)"; roundtrip=0 ;;
    esac
    # The 'rate' atom is what carries stars, and it is written by a different
    # code path than the text frames, so check it separately.
    case "$back" in *Rating*80*) ;;
        *) bad "kid3-cli wrote no star rating back ($hint)"; roundtrip=0 ;;
    esac
    [ $roundtrip -eq 1 ] && pass "kid3-cli writes and reads back title + rating"
fi
rm -rf "$TMP"

# 4. The bundled ffmpeg/libheif are stock Homebrew builds (2026-08-21) — they
#    DO carry the GPL x264/x265 encoders, deliberately (kid3-cli was already
#    GPL, and H.265 re-encoding needs libx265). What matters now is not their
#    absence but that every GPL/LGPL text this pulls in actually shipped —
#    the licensing surface got bigger, so the check has to keep up with it.
echo "== ffmpeg/libheif licensing =="
if [ -x "$HELPERS/ffmpeg" ]; then
    if "$HELPERS/ffmpeg" -hide_banner -encoders 2>/dev/null | grep -qiE 'libx264|libx265'; then
        pass "ffmpeg has the libx264/libx265 encoders (expected — stock Homebrew build)"
    else
        bad "bundled ffmpeg is missing libx264/libx265 — expected the stock Homebrew build"
    fi
fi
gpl_files=""
while IFS= read -r f; do
    case "$(basename "$f")" in libx264*|libx265*|libkvazaar*) gpl_files="$gpl_files ${f#$APP/}" ;; esac
done < <(find "$APP/Contents" -type f)
if [ -n "$gpl_files" ]; then
    for g in $gpl_files; do pass "GPL library bundled (expected): $g"; done
else
    bad "no libx264/libx265 dylib found in the bundle — ffmpeg should have pulled them in"
fi

# Every bundled GPL/LGPL tool needs its license shipped alongside it.
echo "== license texts for every bundled tool =="
LIC="$APP/Contents/Resources/licenses"
for want in ffmpeg-GPLv3-LICENSE.txt exiftool-README.txt exiftool-Artistic-LICENSE.txt \
            kid3-LICENSE.txt libheif-LICENSE.txt libde265-LICENSE.txt \
            x264-LICENSE.txt x265-LICENSE.txt czkawka-LICENSE.txt README.txt; do
    if [ -s "$LIC/$want" ]; then pass "$want"; else bad "missing license text: $want"; fi
done

# 5. Signature, and the version strings Apple validates at notarization.
echo "== signature and bundle metadata =="
if codesign --verify --deep --strict "$APP" 2>/dev/null; then
    pass "code signature valid"
else
    bad "code signature invalid"
fi
if [ -f "$APP/Contents/Resources/AppIcon.icns" ]; then
    pass "app icon present"
else
    bad "Contents/Resources/AppIcon.icns is missing (the app would show a generic icon)"
fi
for f in StatusIconTemplate.png "StatusIconTemplate@2x.png"; do
    if [ -f "$APP/Contents/Resources/$f" ]; then
        pass "menu-bar glyph $f present"
    else
        bad "Contents/Resources/$f is missing (the menu bar would fall back to a system symbol)"
    fi
done
for key in CFBundleShortVersionString CFBundleVersion; do
    v="$(/usr/libexec/PlistBuddy -c "Print :$key" "$APP/Contents/Info.plist" 2>/dev/null)"
    case "$v" in
        ''|*[!0-9.]*|*..*|.*|*.) bad "$key='$v' is not period-separated integers (Apple rejects it)" ;;
        *) pass "$key=$v" ;;
    esac
done

echo
if [ $fail -eq 0 ]; then
    echo "PASS — bundle is self-contained."
else
    echo "FAIL — see above." >&2
fi
exit $fail
