# macOS packaging (`Tidecomb Server.app` + DMG)

Packages the **server** (`tidecomb`) as a menu-bar macOS app distributed by a signed,
notarized DMG — **not** the Mac App Store. Full rationale and the phase plan:
TC-0003.

## Layout

```
packaging/macos/
  Info.plist              LSUIElement menu-bar app metadata (__*_VERSION__ substituted)
  entitlements.plist      hardened-runtime entitlements (distribution build only)
  TidecombApp/
    main.swift            menu-bar wrapper: supervises `tidecomb serve`, menu, restart + rollback
    EnvFile.swift         parse/validate/merge the user's server.env (Foundation only, unit-tested)
    AdvancedSettings.swift  the "Advanced Settings…" editor window
  TidecombAppTests/
    main.swift            EnvFile checks, run by `task macos:test` (bare swiftc, no XCTest)
  licenses/               bundled-tool license texts (see licenses/README.md)
  build-dmg.sh            assembles the .app and (on macOS) the .dmg
  verify-bundle.sh        checks a built .app is genuinely self-contained
  collect-sources.sh      assembles the corresponding-source manifest (task macos:sources)
```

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
which `task macos:sources` and the Settings > Server page (source links next
to each tool) exist to discharge.

Two traps that applied to the from-source build are gone with it, and are
recorded here only because the general shape — "Homebrew auto-detects more
than the flag you set" — is worth knowing if this is ever revisited:
`-DWITH_X265=OFF` alone didn't disable libheif's x264 auto-detection (x264
was present as an ffmpeg dependency), and `-DENABLE_PLUGIN_LOADING=OFF` was
needed because plugin-loaded decoders resolve a build-time-compiled path that
can't work inside a relocatable `.app`.

Upstream renamed `heif-convert` to `heif-dec` in recent libheif releases;
Homebrew ships both names from an identical binary, and
`internal/server/media.go` falls back to `heif-convert`, so both resolve.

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
  Resources/licenses/            GPL/LGPL license texts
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

## Build phases

**Phase 1 — now, Linux or macOS (no Apple account):**
```sh
task build:web      # build web/dist so the dashboard is embedded
task macos:dmg      # cross-compiles tidecomb, stages Tidecomb Server.app under dist/macos/
```
On Linux this stops after staging the `.app` tree (Swift/helpers/signing/DMG
need macOS) and prints what remains.

**Phase 2 — on the M4, no Apple account (done 2026-08-06):**
```sh
brew install ffmpeg exiftool libheif dylibbundler go node
brew install --cask kid3     # kid3 is a GUI cask on macOS, not a formula
task build:web               # embed the dashboard before building tidecomb
task macos:dmg               # compiles the wrapper, bundles arm64 tools, ad-hoc signs, builds the DMG
```
Xcode proper (not just the CLI tools) supplies the `swiftc` used for the
wrapper. Produces a locally runnable, ad-hoc-signed app: a locally built app
has no quarantine attribute, so Gatekeeper won't block it — a full functional
test at zero Apple cost. `spctl -a` still reports `rejected` for an ad-hoc
build; that is expected and only matters for distribution.

To confirm the bundle is genuinely self-contained, run every helper with
Homebrew off `PATH` — this is what catches a tool that still reaches into
`/opt/homebrew`:

```sh
H="dist/macos/Tidecomb Server.app/Contents/Helpers"
for t in ffmpeg ffprobe exiftool kid3-cli heif-convert; do
    env -i PATH="$PWD/$H:/usr/bin:/bin" "$t" -version 2>&1 | head -1
done
```

**Phase 3 — distribution ($99 Apple Developer account):**
```sh
DEVELOPER_ID="Developer ID Application: Your Name (TEAMID)" task macos:dmg
xcrun notarytool submit dist/macos/Tidecomb-*.dmg --keychain-profile <p> --wait
xcrun stapler staple dist/macos/Tidecomb-*.dmg
```
Then publish to GitHub Releases. Add the license texts under `licenses/` first.

## Scope

Start **arm64-only** (Apple Silicon). Set `ARCH=amd64` for an Intel build, or
ship separate per-arch DMGs (Jellyfin's approach). `VERSION=x.y.z` overrides the
`git describe` default.
