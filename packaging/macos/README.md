# macOS packaging (`Tidecomb Server.app` + DMG)

Packages the **server** (`tidecomb`) as a menu-bar macOS app distributed by a signed,
notarized DMG — **not** the Mac App Store. Full rationale and the phase plan:
TC-0003.

## Layout

```
packaging/macos/
  pins.json               every bundled third-party component: version, SHA-256, license, source
  pins.py                 downloads, verifies and unpacks the pins
  bundle.py               puts the pinned tools into the app and rewrites their library references
  licenses.py             writes the license texts and notices into the app
  sources.py              the source list; checks each link; packs the sources archive
  build-dmg.sh            assembles and signs the .app, and for a local build the .dmg
  make-dmg.sh             app -> disk image
  signing.py              finds the Developer ID identity; checks what it signed
  install-app.sh          replaces the installed app with a built one and relaunches it
  release.py              the release: build (publishes nothing), then publish (draft)
  check_bundle.py         checks what the built app holds
  verify-bundle.sh        checks that the bundled tools run
  compat-check.sh         runs internal/ffmpegcompat against the bundled ffmpeg (about 2 minutes)
  test_gates.py           shows check_bundle, pins and sources failing on bad input
  test_release.py         shows the signing, notary and publish checks refusing bad input
  pins_check.py           reports which pins have a newer release (changes nothing)
  test_pins_check.py      shows that report judging versions right, on canned data
  Info.plist              LSUIElement menu-bar app metadata (__*_VERSION__ substituted)
  TidecombApp/            the Swift menu-bar wrapper
  TidecombAppTests/       EnvFile checks, run by `task macos:test` (bare swiftc, no XCTest)
  licenses/               the one license text kept by hand (see licenses/README.md)
```

## Pinned downloads

Nothing third-party comes from what is installed on the build Mac. `pins.json` names each download by version and
SHA-256: Homebrew's macOS 26 bottles (fetched from ghcr.io by digest), kid3's disk image and upstream's
`czkawka_cli`. Entries of kind `inside` are code compiled into another component (TagLib, utfcpp, Qt). Downloads are
cached in `.cache/macos-pins/`, named by checksum and verified on each use. Homebrew may stop serving old bottles; the
cache is then the only copy this project holds.

**The ffmpeg compatibility suite** (`task macos:compat`, also a step of `task macos:verify` and of the release
build) runs `internal/ffmpegcompat` with the app's `Helpers` first on `PATH` and only `/usr/bin` and the Go toolchain
after it, on generated media: smart cut, Encode, HLS, thumbnails, photos, chapters, subtitles, waveform and capped
audio. It fails the build on any failing case, on a suite that ran against another ffmpeg than the bundled one, and on
fewer than 150 recorded cases (a run that mostly skipped). The per-case report is kept in
`dist/macos/compat-report.jsonl`; to compare a new pin with the old one, keep the old report and run
`scripts/ffmpeg-compat/diff-reports.sh old.jsonl new.jsonl`. Run it after **every** ffmpeg, x264 or x265 change.

**Learning that a version moved.** `task macos:pins:check` lists each pin against the newest release where it is
published (Homebrew's formula API and bottle registry, KDE's listing for kid3, GitHub for czkawka). It marks a newer
release `eligible` once it is 7 days old, as `task security:pins` does for the scanners, and `waiting` before that. It
writes nothing and reads only public pages. Exit 1 means a pin could move, 2 means a source could not be read. It cannot
tell whether a release fixes a security problem: read each eligible component's release notes. A pin that Homebrew
renamed or split into version streams (`whisper.cpp`, and `openssl@4` by its own name) names its formula in a `formula` field. Run it
before every release and whenever a security advisory names a bundled component; `task macos:test:pins` shows the report
itself judging correctly.

**Changing a version** is a deliberate edit, and the pin report does not make it. ffmpeg's version and source must be
`packaging/ffmpeg/ffmpeg.conf`'s, which the container image and the Windows build use: `task test` fails when they differ.

1. Pick the version and its `arm64_tahoe` (or `all`) bottle digest from
   `https://ghcr.io/v2/homebrew/core/<name>/manifests/<version>`; kid3 and czkawka are their projects' downloads.
2. Update `version`, `sha256`, `license_files` and, for a copyleft component, `sources` (the recipe inside the new
   bottle names the source URL and checksum). czkawka's version and source digest also appear in the `Dockerfile`.
   After a kid3 change, take TagLib's, utfcpp's and Qt's versions again from kid3's `build.sh` and the app.
3. `task macos:dmg` (which runs the compatibility suite), `task macos:test:gates`, then the functional tests below on a signed build.
   `task macos:test:isolated` runs that feature test with `/opt/homebrew` and `/usr/local` unreadable to the server and its helpers
   (`sandbox-exec`), so a library or plugin loaded only from this Mac's Homebrew fails here and not on a user's Mac; it leaves transcription out.
   During a release, `release:macos:build` ends by naming it with the version (`task macos:test:isolated VERSION=x.y.z`), and with
   that `VERSION` a pass ends by printing what is left: the image run, the draft, and what to do on GitHub (`release.py next`).
   The compatibility suite is the regression test for a moved ffmpeg, x264 or x265 pin (`task compat:images` compares against the container images).

## Release

```sh
task release:macos:build VERSION=x.y.z                                # signed, nothing sent anywhere
task release:macos:build VERSION=x.y.z -- --submit-to-apple           # also notarized and stapled
task release:macos:publish VERSION=x.y.z                              # DRAFT release of that same file
```

`build` needs a clean tree at `origin/main` (`--candidate` allows another commit, for testing; it cannot be
published), a Developer ID Application certificate in the keychain and, to notarize, a notarytool keychain profile
(`tidecomb-notary`, or `$NOTARY_PROFILE`):
`xcrun notarytool store-credentials tidecomb-notary --apple-id <id> --team-id <team>`, which prompts for an
app-specific password. No identity, team id or credential belongs in the repository. `--keep-sources <dir>` keeps a
private copy of the verified source downloads, to fall back on if a link dies.

A notarized build takes about 75 minutes, most of it two waits at Apple (the app took 34 minutes on the first run). The build
keeps the display and the Mac awake with `caffeinate` while it runs, because a locked screen makes the stored notary
credentials unreadable (notarytool then says "No Keychain password item found", although the item is there; this failed the
image submission on 2026-12-02 after the app had been accepted). Before each submission it checks the credentials and, if
they cannot be read, waits and retries every 30 seconds for up to an hour instead of failing, so unlocking the Mac is
enough. Locking the screen by hand still blocks it until you unlock.

Order, stopping at the first failure: preflight, dashboard from the lock file, build and sign, tool check, ffmpeg
compatibility suite, content check, signature check, every source link; then, with `--submit-to-apple`, notarize and staple the app, make and sign
the disk image, notarize and staple it, and check it as Gatekeeper would. `publish` never rebuilds.

The draft's notes list the two assets and point to the container image: `docker pull ghcr.io/tidecomb/tidecomb-server:latest` and
the package page, which lists every version. They do not name this release's version for the image, so the two releases do not
have to be cut together. **Editing a draft through the API** (`gh api -X PATCH`) resets its tag name to an `untagged-...`
placeholder (seen 2026-12-02): send `tag_name` and `target_commitish` again, or edit the draft on GitHub.

**Before publishing**, `task macos:test:isolated VERSION=x.y.z` on the built app is the test. It does not run
transcription or a RAW photo; try those by hand when what they depend on has changed. There is no manual download
test on a second Mac. The build already has Gatekeeper assess the image and the app, and `publish` compares the
draft's downloads with the tested files. Not covered: a real first launch of a quarantined download.

**Testing on this Mac.** `task macos:reinstall` rebuilds an ad-hoc signed app from the working tree and installs it: the same
code and pinned helpers as a release, but not the release's signature or checks, and without the license texts
(`SKIP_LICENSES`). `task macos:install:signed` installs the
Developer ID signed app that `release:macos:build` left in `dist/macos` (it rebuilds nothing, refuses an app that is not
signed for release, and prints when that app was built beside the current commit's time, so a stale build is easy to spot). Both replace the installed app
and keep its data. The last test before publishing is still the notarized image, opened as a downloaded file.

The hardened runtime has **no entitlements**. Add one only for a failure seen on a signed build.

## Assumptions to recheck

The source arrangement is links and build recipes, not our own copy (2026-12-01).

| Assumption | How it is rechecked | If it stops holding |
|---|---|---|
| Every source link works and serves the same bytes | `release.py` downloads each one at build and again at publish | Point the pin at another copy of the same checksum, or host the source ourselves (`--keep-sources` copies) |
| A link keeps working while the DMG is offered | **Nothing checks this after publishing.** Run `python3 -I packaging/macos/sources.py verify .cache/macos-pins --fresh` from time to time | Same, or withdraw the download |
| Homebrew serves the pinned bottles | Any build with an empty cache | Keep the cache, or repin |

## ffmpeg and libheif are stock Homebrew builds

Homebrew's ffmpeg is configured `--enable-gpl --enable-version3` for x264 and
x265 — encoders this project doesn't invoke today (`internal/convert` only
ever stream-copies video, `-c:v copy`, and the sole encoder used is ffmpeg's
native `aac`) — and its libheif links **x265** (GPL-2.0+) to *encode* HEIC,
which this app only ever decodes. An earlier design (through 2026-08-20)
built both from source with every GPL-capable encoder switched off, to keep
the DMG's ffmpeg/libheif components LGPL-3 instead of GPL-3.

That was dropped 2026-08-21: `kid3-cli` was already bundled and is
GPL-2.0+/3.0 (see `licenses/README.md`), so the from-source build never kept
the *product* GPL-free — only these two components' own classification
tidier — while carrying real ongoing cost (the two traps below, a 40s+25s
build step, checksums to bump every release). It also blocked a planned
feature: H.265 re-encoding of phone video to shrink library size needs
`libx265`, which the old LGPL-only build deliberately excluded. `tidecomb` still
only ever *exec's* these tools (never links them), so this doesn't change
what license the server's own code can carry — see the licensing section of
`TC-0003`. What it does change is the
source-availability duty the DMG carries for ffmpeg/libheif specifically,
which `sources.py` and the list it writes into the app exist to meet.

Two traps that applied to the from-source build are gone with it, and are
recorded here only because the general shape — "Homebrew auto-detects more
than the flag you set" — is worth knowing if this is ever revisited:
`-DWITH_X265=OFF` alone didn't disable libheif's x264 auto-detection (x264
was present as an ffmpeg dependency), and `-DENABLE_PLUGIN_LOADING=OFF` was
needed because plugin-loaded decoders resolve a build-time-compiled path that
can't work inside a relocatable `.app`.

Upstream renamed `heif-convert` to `heif-dec` in recent libheif releases;
`bundle.py` copies it in as `heif-convert`, a name `internal/server/media.go`
looks for.

The assembled bundle:

```
Tidecomb Server.app/Contents/
  Info.plist
  MacOS/TidecombServer       the Swift wrapper (CFBundleExecutable)
  MacOS/tidecomb-server        the Go server binary (embeds web/dist)
  Helpers/                       ffmpeg, ffprobe, heif-convert, heif-thumbnailer
    lib/                         their Homebrew dylibs, relocated
    kid3/{MacOS,Frameworks}/     kid3-cli + the Qt frameworks it links
    kid3-cli   -> kid3/MacOS/kid3-cli
    exiftool   -> ../Resources/exiftool/exiftool
  Resources/exiftool/            the Perl script + its Image/ and File/ modules
  Resources/licenses/            license texts, notices and SOURCES.txt
```

The wrapper prepends `Contents/Helpers` to `PATH` before launching `tidecomb serve`,
so the server's existing `exec.LookPath("ffmpeg")` calls resolve to the bundled
tools — **no server-side code changes required.**

Two tools cannot simply be copied into `Helpers/`, hence the indirection above:

- **exiftool** is a Perl script, and Homebrew's `bin/exiftool` hardcodes an
  absolute Cellar path into `@INC` — a copy of it works only on the build
  machine. The build vendors the *upstream* script from `libexec/bin`, which
  resolves `@INC` relative to itself and follows a symlinked `$0`. It lives
  under `Resources/` because `codesign` treats everything in `Contents/`
  outside `Resources/` as code and refuses to seal the app over loose `.pm`
  files.
- **kid3-cli** links `libkid3-core` and Qt via `@executable_path/../Frameworks`,
  so it needs that relative layout mirrored (~9 MB of the 79 MB cask).

## Scope

**arm64 only** (Apple Silicon), macOS 26 or later. Another architecture needs its own pins.

For a local build: `task macos:dmg` (ad-hoc signed; it opens on this Mac only). On Linux the script stops after
staging the `.app` tree.
