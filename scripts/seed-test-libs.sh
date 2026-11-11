#!/usr/bin/env bash
#
# Seed the repo-local test libraries (libraries-test/, gitignored) with a
# small, metadata-rich set of *synthesized* media — the stable fixture set the
# host-side `task run` / `task scan:local` flow reads from .data/mm-local.db.
#
# It is deliberately varied so search/filter fixtures are meaningful:
#   - every kind (audio/video/photo) is represented
#   - ratings span 1..5 stars AND some files are left UNRATED (for --missing rating)
#   - keywords, genres and titles are present on some files, absent on others
#
# Idempotent: media files are only synthesized when missing (so it never
# clobbers hand-curated fixtures), while tags are (re)applied every run.
#
# Media is synthesized only — never copies the maintainer's real libraries.
# Tools: ffmpeg (synthesis), kid3-cli (MP4/m4a tags: title/artist/genre/rating/
# keywords), exiftool (photo XMP Rating + MWG:Keywords).

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
LIBS="$ROOT/libraries-test"

log()  { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m warn:\033[0m %s\n' "$*" >&2; }

for t in ffmpeg kid3-cli exiftool; do
    command -v "$t" >/dev/null || { warn "$t not found on PATH — install it (see 'task macos:deps')"; exit 1; }
done

# kid3 rating is a 0..100 percent that tidecomb maps to stars (×20): 100=5★ … 20=1★.
# Set title/genre/date/keywords/rating on an MP4/m4a in one invocation.
# Usage: av_tag <file> <title> <genre> <year> <rating|-> <keywords|->  [artist album]
av_tag() {
    local f="$1" title="$2" genre="$3" year="$4" rating="$5" kw="$6" artist="${7:-}" album="${8:-}"
    local -a c=(-c "set title \"$title\"" -c "set genre \"$genre\"" -c "set date \"$year\"")
    [ "$rating" != "-" ] && c+=(-c "set rating $rating")
    # kid3's "keywords" frame is one comma-separated string (keywords.Join uses
    # ", "), which mp4tags splits back into values — see internal/tagwrite.
    [ "$kw" != "-" ]     && c+=(-c "set keywords \"${kw//;/, }\"")
    [ -n "$artist" ]     && c+=(-c "set artist \"$artist\"")
    [ -n "$album" ]      && c+=(-c "set album \"$album\"")
    kid3-cli "${c[@]}" "$f" >/dev/null
}

# --------------------------------------------------------------- audio (empty)
# A tiny catalogue: two artists, distinct genres, a spread of ratings, and one
# deliberately unrated track. Laid out Artist/Album so the browse tree has depth.
log "audio: synthesizing tagged tracks"
audio_track() { # <relpath> <freq> <dur> ... tag args
    local rel="$1" freq="$2" dur="$3"; shift 3
    local f="$LIBS/audio/$rel"
    mkdir -p "$(dirname "$f")"
    [ -f "$f" ] || ffmpeg -nostdin -v error -f lavfi -i "sine=frequency=$freq:duration=$dur" -c:a aac "$f"
    av_tag "$f" "$@"
}
#           relpath                                  freq dur  title          genre       year rating kw               artist       album
audio_track "Nova Waves/Neon Tide/01 - Ignition.m4a"  330  4   "Ignition"     Electronic  2024 100    "synth;night"    "Nova Waves" "Neon Tide"
audio_track "Nova Waves/Neon Tide/02 - Neon Tide.m4a" 392  4   "Neon Tide"    Electronic  2024 80     "synth"          "Nova Waves" "Neon Tide"
audio_track "Nova Waves/Neon Tide/03 - Afterglow.m4a" 440  4   "Afterglow"    Electronic  2024 60     "-"              "Nova Waves" "Neon Tide"
audio_track "The Ferns/Green Room/01 - Acorn.m4a"     262  4   "Acorn"        Folk        2023 40     "acoustic"       "The Ferns"  "Green Room"
audio_track "The Ferns/Green Room/02 - Meadow.m4a"    294  4   "Meadow"       Folk        2023 "-"    "acoustic;live"  "The Ferns"  "Green Room"

# --------------------------------------------------------------- photos (2026)
# A handful of solid-colour JPEGs carrying XMP Rating + MWG:Keywords + a capture
# date, dropped into the year folder the tree was missing.
log "photos: synthesizing tagged stills into 2026/"
photo() { # <name> <colour> <rating|-> <keywords> <date YYYY:MM:DD> <title>
    local name="$1" colour="$2" rating="$3" kw="$4" date="$5" title="$6"
    local f="$LIBS/photos/2026/$name"
    mkdir -p "$(dirname "$f")"
    [ -f "$f" ] || ffmpeg -nostdin -v error -f lavfi -i "color=c=$colour:s=800x600" -frames:v 1 "$f"
    local -a a=(-P -overwrite_original -DateTimeOriginal="$date 12:00:00" -XMP:Title="$title")
    [ "$rating" != "-" ] && a+=(-Rating="$rating")
    # MWG:Keywords is a list tag: one repeated flag per value (a single
    # comma-joined string would be stored as one keyword). Replaces the list
    # each run, so re-seeding is idempotent.
    local IFS=';'; read -ra kws <<< "$kw"; unset IFS
    for k in "${kws[@]}"; do a+=(-MWG:Keywords="$k"); done
    exiftool "${a[@]}" "$f" >/dev/null
}
photo beach-sunset.jpg orange 5 "beach;sunset;vacation" 2026:01:15 "Beach Sunset"
photo city-night.jpg   navy   3 "city;night"            2026:02:20 "City Night"
photo forest-hike.jpg  green  - "forest;hike"           2026:03:10 "Forest Hike"

# --------------------------------------------------------------- videos (tag)
# The clips already exist untagged; enrich a subset in place. clip3/4/7/8,
# portrait-tall and beach/clip* left alone stay untagged on purpose so
# `--missing rating` / `--missing genre` return real rows.
log "videos: tagging a subset of existing clips"
vtag() { # <relpath> title genre year rating kw
    local f="$LIBS/videos/$1"; shift
    [ -f "$f" ] || { warn "video not found, skipping: $f"; return; }
    av_tag "$f" "$@"
}
#    relpath                title           genre   year rating kw
vtag "beach/clip1.mp4"      "Sunrise Surf"  Sports  2025 100    "beach;surf;summer"
vtag "beach/clip2.mp4"      "Tide Pools"    Nature  2025 60     "beach;nature"
vtag "city/clip5.mp4"       "Downtown"      Travel  2025 80     "city;street"
vtag "city/clip6.mp4"       "After Dark"    Travel  2025 40     "city;night"
vtag "beach/chaptered-90s.mp4" "Chaptered 90s" Demo 2025 100    "demo;chapters"

log "done — now scan: TIDECOMB_DB_PATH=.data/mm-local.db ./tidecomb scan  (or: task scan:local)"
