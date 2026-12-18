# Tidecomb Media Server

**Your media library, still yours.** Tidecomb indexes the photos, video and audio
already sitting in your own directory tree, and writes descriptive metadata —
titles, genres, star ratings, chapters — **back into the files themselves**
rather than into a private catalog.

The SQLite index is derived and disposable. Delete it, run `tidecomb scan`, and it
rebuilds from the files. Nothing about your library is locked inside this tool,
which is the entire point.

[Screenshots](https://tidecomb.com/screenshots) · [Downloads](https://tidecomb.com/download) · [iPhone and iPad app](https://apps.apple.com/app/id6838970804) · [Android app](https://play.google.com/store/apps/details?id=com.tidecomb.app)

---

## Why this, and not Plex or Jellyfin

There is real overlap. Tidecomb browses, searches and plays your library from the
web dashboard and the phone and tablet apps. The server direct-plays the original
files and can fall back to a live software transcode when a client can't play one. What sets it
apart is where the metadata lives (below), and that it edits it: ratings, tags,
chapters, subtitles, cuts.

What it isn't is a living-room media center: there is no TV app yet (a Roku app
is in development; Apple TV is a possibility, but not planned yet), no
hardware-accelerated transcoding, no live TV or DVR. So running it alongside Plex
or Jellyfin is a reasonable setup: keep one of those for the TV, and use this to
own, search and fix the underlying files.

If your complaint is specifically *"my metadata is wrong and the server won't
let me fix it permanently"* — that is the problem this solves.

| | Media servers | Tidecomb |
|---|---|---|
| Source of truth | a database | **the files on disk** |
| Where your edits go | private catalog, or `.nfo` sidecars | **inside the file's own tags** |
| Losing the database | re-tag everything by hand | costs nothing — rescan |
| Moving to another tool | export, if it lets you | any tool that reads standard tags |
| Directory layout | naming conventions required | **whatever you already have** |
| Backups | database *and* files | back up the files. That's all. |

What that buys you in practice:

- **Star ratings other tools can't see.** Ratings live in the MP4 `rate` atom,
  which `ffprobe` cannot read at all — so every tool built on ffprobe is
  structurally blind to them. `tidecomb` ships its own MP4 tag parser and reads and
  writes them directly, in `.mp4`, `.m4a` and `.m4b`.
- **Chapter editing**, with a player and timeline. Drop a chapter at the
  playhead, remux with `-c copy` — no re-encode.
- **Duplicate and near-duplicate cleanup, built in.** *Identical* copies are
  found from the index alone, with no file reads, so the answer is instant even
  on a large library. *Similar* media — the same photo resized, a video
  re-encoded at a lower bitrate, a song ripped twice — shares no bytes, so it is
  found by perceptual hashing with the bundled
  [Czkawka](https://github.com/qarmin/czkawka) helper (optional when you build
  from source). Either way you review
  the groups in the dashboard and move, organize or delete the extras. Plex and
  Jellyfin have nothing like it; it is a separate tool you run by hand.
  See [Finding duplicates](docs/user/usage.md#finding-duplicates).
- **Subtitle playback and editing.** Text-based tracks (SRT, MP4 `mov_text`,
  ASS) show up with a CC toggle, edit line-by-line or as raw SRT, and tracks
  can be deleted outright — restricted to the MP4-family write path (`.mp4`,
  `.m4v`, `.mov`, `.m4a`, `.m4b`); MKV subtitles are read/export only, and
  bitmap formats (PGS, VobSub) can't be played or edited at all.
- **Frame-accurate smart cut.** Most of a trim is a lossless stream copy; only
  the head and tail segments a keyframe won't land on get re-encoded, so
  cutting a clip doesn't mean re-encoding the whole thing.
- **Batch re-encode to a named profile.** Server-defined h265 encode profiles,
  applied to one file or a selection — separate from the on-demand transcode
  above, which only ever fires when playback itself fails.
- **Canon RAW (`.cr2`) indexes and browses** alongside JPEGs, thumbnailed from
  the embedded preview. Editing its tags means converting to HEIC or JPEG
  first — RAW files can't be written back to in place.
- **Scheduled scans, per library** — daily, weekly or monthly, run by `tidecomb
  serve` itself. Cron still works if you'd rather drive it externally.
- **Photo ratings and keywords that round-trip.** EXIF/XMP via exiftool, so
  years of Lightroom stars come across and go back.
- **Photos, video and audio in one library, under one search.** Photo-focused
  tools generally have no audio at all.
- **Offline drives stay searchable.** Unplug a library's disk and its records
  are kept, not purged — still browsable and searchable, read-only, until it
  comes back.
- **Video that fails to play is transcoded, only then, and only for that file.**
  Direct play stays the default for every client that works, permanently. When a
  file genuinely will not play — a container the browser cannot demux, an audio
  track it cannot decode, a codec it lacks — the server segments it on the fly so
  it plays with the scrub bar and chapters intact. ⚠️ **This is the one feature
  that needs real CPU**, roughly one busy core per viewer watching such a file;
  files that fail only on their container or audio are remuxed instead and cost
  almost nothing. It can be narrowed to remux-only, or switched off, from
  Settings > Server.
- **Nothing phones home.** The server makes no outbound connection unless
  a global admin turns on one of two optional features, both **off** by
  default, in Settings > Setup:
  - **Downloads** of optional components: fetches a URL and checksum pinned in
    this repo's own source, once, when an admin presses Install.
  - **Online artwork lookup** for audio: when a user with write access to a
    library runs a lookup, sends the artist, album and title text, from the
    tags or typed into a custom search (or a release's catalog id) to Apple's iTunes Search API and to MusicBrainz and
    the Cover Art Archive, and nowhere else (`itunes.apple.com`,
    `*.mzstatic.com`, `musicbrainz.org`, `coverartarchive.org`, `archive.org`
    and `*.archive.org`). See [Online artwork lookup](docs/user/artwork-lookup.md).

  There is no endpoint the server reports to and nothing it fetches
  unbidden: no scan, schedule or maintenance pass makes a request. You don't
  have to take that on faith: `grep -rln 'http.Client\|http.Get' internal/`
  comes back with those two packages' clients, `internal/setup/install.go`
  and `internal/artlookup/client.go`, and nothing else.
- **One static Go binary and an embedded SQLite file.** No Postgres, no Redis,
  no ML container, no service to run.
- **Non-destructive by default.** Writes preserve permissions but deliberately
  let mtime advance, so an edit still shows up to your backup or sync tool's
  own change detection (rsync's default quick-check included) instead of
  silently never reaching a backup, and file records survive a `mv` without a
  full-file checksum.

## What it deliberately doesn't do

Worth knowing before you install it:

- **No hardware-accelerated transcoding, and no adaptive bitrate.** Playback is
  direct play — the original bytes over HTTP Range, zero CPU to serve — for every
  browser and app that can decode the file, which is nearly all of them. A file
  that *fails* to play falls back to a live software transcode (see below), and
  that is the one expensive thing this server does.
- **Subtitles aren't searchable.** Cue text never enters the index — only
  whether a file has a subtitle track at all is. (Playback, editing and
  deletion of text-based tracks are supported; see above.)
- **No online metadata lookup for video or photos** — no TMDB, no posters or
  fanart. For audio there is one optional feature, off by default:
  [online artwork lookup](docs/user/artwork-lookup.md) finds a
  missing album cover and fills a missing album, genre or year. Picard and
  beets are far better at *acquiring* correct metadata than this will ever
  be; a good pairing is Picard or beets to acquire, this to curate, search
  and serve.
- **No automatic camera-roll backup.** The Apple and Android apps upload the
  files or folders you choose (the Apple app can also pick from the camera
  roll), but only when you ask; nothing runs unattended in the background yet.
  For hands-off backup today: Syncthing, a network share, or a dedicated photo
  server such as Immich.
- No live TV or DVR, no face detection or semantic search, no watch/resume
  progress, no RAW beyond Canon's `.cr2` (DNG, NEF, ARW, CR3, TIFF, ORF, RW2
  aren't indexed), and no built-in TLS — put it behind a reverse proxy if it
  needs to face the internet.

---

## Get the server

**Container (64-bit Intel and AMD, `amd64`, or 64-bit ARM, `arm64`):** run the published image,
`ghcr.io/tidecomb/tidecomb-server`. No download of the source is needed:
follow [Run the published image](docs/user/deploy-container.md#run-the-published-image).

**From source:**

```sh
git clone https://github.com/tidecomb/tidecomb-server.git
cd tidecomb-server
```

## Install (macOS)

For an Apple Silicon Mac with macOS 26 or later. Download
`Tidecomb-Server-<version>-arm64.dmg` from the
[latest release](https://github.com/tidecomb/tidecomb-server/releases/latest). It
is signed with a Developer ID and notarized by Apple, so it opens with macOS's
ordinary "downloaded from the Internet" prompt.

Open the DMG, drag **Tidecomb Server.app** to your Applications folder
and launch it. A photo-stack icon appears in the menu bar — there's no Dock
icon and no window. **It will ask you to create an administrator account, which
isn't optional**: the server refuses to listen on anything but loopback without
credentials, so this account is what makes it reachable from your phone at all.

To build the app yourself instead, from the source above, you need Xcode, Go,
Node.js, Python 3.12 or newer and [Task](https://taskfile.dev):

```sh
task macos:deps     # once: installs Go, Node.js and Python with Homebrew
task macos:dmg      # builds the app and an ad-hoc signed DMG in dist/macos/
```

An app you build is ad-hoc signed: it opens on the Mac that built it, but macOS
blocks it if you copy it to another one.

The dashboard is at **<http://127.0.0.1:8080>**.

The app carries its own copies of ffmpeg, exiftool, kid3-cli and the libheif
tools, so there is **nothing to install with Homebrew** on the Mac that runs
it. More detail in [docs/user/deploy-macos.md](docs/user/deploy-macos.md).

## First run

1. **Add a library.** Dashboard → **Settings → Libraries**. Point it at a
   folder and pick a type — `video`, `photo` or `audio`. There is no config
   file; libraries live in the database. (Or from a terminal:
   `tidecomb library add --id videos --name Videos --path /path/to/media --type video`.)
2. **Scan it.** Press Scan on the library row. It runs in the background, shows
   live progress, and closing the tab won't stop it. Later scans are
   incremental — only changed files are re-read — and files you've deleted on
   disk are dropped from the index automatically.
3. **Browse, search, rate.** Photo libraries open as a thumbnail grid; press
   `0`–`5` to rate. Full-text search covers titles, artists, albums, genres,
   comments *and* the file path, so untagged files are still findable by name.
   `tidecomb search --missing rating` finds what still needs attention.
4. **Reach it from your phone.** **Share on Local Network** in the menu-bar
   menu is on by default — it advertises over Bonjour so the phone apps find
   the server without anyone typing an IP. macOS asks for **Local Network**
   permission the first time; discovery silently fails if you decline it. Turn
   the setting off on Wi-Fi you don't trust and it rebinds to loopback.

## Other ways to run it

Docker and Docker Compose, with the published image or your own build:
[docs/user/deploy-container.md](docs/user/deploy-container.md).
Building from source: `task build` builds the dashboard and then the binary (run
`task` to list every task). The dashboard is embedded in the binary, so a bare
`go build` needs `cd web && npm ci && npm run build` first.

## Phone and tablet apps

Native clients live in separate repos — Android (Kotlin/Compose) and Apple
(SwiftUI, one universal app for iPhone, iPad and Mac). Both are solid in day-to-day
use: log in, browse, search, direct-play video, background audio, and
automatic discovery of servers on your network. The Apple app also has
Picture-in-Picture and a play queue. CarPlay support, to play in your vehicle, is
coming soon. Android Auto is not supported yet. Both apps can sync
collections for offline use. The app for iPhone and iPad is
[on the App Store](https://apps.apple.com/app/id6838970804) and the Android app is
[on Google Play](https://play.google.com/store/apps/details?id=com.tidecomb.app); the Mac app is coming soon.

## Status

**The server** (Tidecomb Media Server, including the web dashboard) is licensed
under the GNU Affero General Public License v3.0 (see [LICENSE](LICENSE)) and is
fully open source. You don't need to buy anything to run it or to use it from a
browser. The AGPL is the GPL plus one condition: if you modify the server and let
others use it over a network, you must offer them your modified source. Running it
unmodified, for yourself or others, carries no such obligation.
If you do run a modified build, point `--source-url` (`$TIDECOMB_SOURCE_URL`) at
where you publish it; the dashboard's Settings page and `GET /api/version` show
that link to every user.

Contributions are welcome; see [CONTRIBUTING.md](CONTRIBUTING.md).

**The native Android and Apple apps** are a separate codebase, distributed as
apps rather than published as source. Everything works the same through the web
dashboard except the handful of things that only make sense on a phone (offline
sync, camera-roll upload). The Android app is free to install and syncs
up to 5 GB for free; a one-time purchase, Unlimited Sync, removes the limit. Pricing
is meant to cover one developer's hosting costs, not to be a business.

## Supporting the project

The server is free and stays free. If it's useful to you and you'd like to chip in,
you can [sponsor Tidecomb on GitHub](https://github.com/sponsors/tidecomb), once or
monthly. It's entirely optional, buys nothing extra, and nothing in the server or the
dashboard asks for it.

## Documentation

- [docs/user/usage.md](docs/user/usage.md) — configuration, scanning, searching
- [docs/user/authentication.md](docs/user/authentication.md) — logging in, roles, API token
- [docs/user/metrics.md](docs/user/metrics.md) — the Prometheus endpoint
- [docs/user/artwork-lookup.md](docs/user/artwork-lookup.md) — optional online artwork lookup: what is sent, where, and who can turn it on
- [docs/developer/openapi.yaml](docs/developer/openapi.yaml) — the HTTP API (OpenAPI 3.1)
- [SECURITY.md](SECURITY.md) — reporting a vulnerability

Code comments and commit messages cite ids such as `TC-0123`. They point to the
maintainer's private design tracker, which isn't published.
