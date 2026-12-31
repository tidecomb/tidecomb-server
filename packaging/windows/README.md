# Windows packaging (portable zip)

Packages the **server** (`tidecomb.exe`) as a portable zip for Windows: no
installer, and whoever runs it needs no Docker Desktop or Linux VM. **It is built
on Linux or macOS and only tested on Windows.** `tidecomb` is pure Go (CGO off),
so it cross-compiles; FFmpeg and `dcraw_emu` are built from source with MinGW-w64,
and the other tools are prebuilt Windows downloads pinned by SHA-256, so
assembling the zip needs no Windows machine. What does need real Windows is
checking that the tools *run* (the macOS DMG hit the same class of problem), so
that step is a short manual pass on a laptop. Full rationale: `TC-0041`.

## Layout

```
packaging/windows/
  fetch-tools.sh        downloads each tool (cached, SHA-256-checked) and stages it into tools/
  build-zip.sh          cross-compiles tidecomb.exe and zips it with the staged tools
  verify.sh             static check of the zip (files present, 64-bit PE, CRLF); any host
  verify-bundle.ps1     run-it check; runs on the Windows laptop, against the copied zip
  start.bat             end-user launcher (copied into the zip, CRLF-converted)
  cleanup.bat           end-user uninstall/cleanup (same)
  README-windows.txt    end-user instructions (same)
  NOTICE.txt            third-party components, their licenses and where the source is (same)
  licenses/             the GNU license texts (copied into the zip)
  sources.json          every component inside the bundled programs, with its pinned source
  sources.py            checks that list against the zip and packs the sources archive
  build-ffmpeg.sh       builds ffmpeg.exe and ffprobe.exe (ffmpeg/Dockerfile, ffmpeg/build.sh)
  installer.iss         Inno Setup script: drafted, not currently used
                          (see "A friendlier installer, if it's ever needed" below)
  tools/                NOT committed: staged by fetch-tools.sh, one subfolder per tool,
                          gitignored like dist/. Downloads are cached in .cache/windows-tools/.
```

### One subfolder per tool, not one shared `bin\`

Each entry in `tools\` (and the `bin\` it's copied into inside the built zip)
is its **own** subfolder — `tools\kid3-cli\`, `tools\czkawka\`, `tools\vips\`,
etc. — never files dumped together into one flat folder. Several of these
ship their own copy of common runtime DLLs (kid3-cli's Qt/MinGW build and
czkawka_cli's Rust/MinGW build both carry a `libstdc++-6.dll`, `libgcc_s_seh-1.dll`,
and `libwinpthread-1.dll`, and they are not guaranteed to be the same build) —
extracting them into a shared folder makes installing one silently overwrite
the other's copy with a possibly-incompatible version, or prompts you to
overwrite and leaves you guessing which tool it'll break.

This works because of the same fact the top of this doc already relies on:
Windows resolves a process's DLLs from *that exe's own directory* first, not
from wherever else a same-named DLL happens to sit. tidecomb still finds each tool
by bare name (`exec.LookPath` — see `internal/tagwrite`, `internal/similar`,
etc.), so `start.bat` adds every `bin\<tool>\` subfolder to `PATH` at launch
rather than a single `bin\`. `build-zip.ps1` copies each `tools\<name>\`
subfolder into the zip's `bin\<name>\` preserving that structure; if `tools\`
has no subfolders (files dropped in flat, or empty) it warns instead of
guessing.

## What tidecomb actually shells out to (from `Dockerfile`)

The versions and hashes are pinned at the top of `fetch-tools.sh` (FFmpeg's in
`packaging/ffmpeg/ffmpeg.conf`); the staged
set is recorded in `bin\VERSIONS.txt` inside the zip.

| Tool | Role | Staged into | What `fetch-tools.sh` takes |
|---|---|---|---|
| `ffmpeg`, `ffprobe` | chapters, video technical metadata, encode quality check | `tools/ffmpeg/` | **Built from source** by `build-ffmpeg.sh` in a Linux container (needs Docker; cached), with the container image's library list. So the zip holds no DVD or Blu-ray library. |
| `exiftool` | EXIF/XMP read; carries metadata onto RAW-converted output | `tools/exiftool/` | exiftool.org's 64-bit Windows zip (hosted on SourceForge): `exiftool(-k).exe` renamed `exiftool.exe`, plus its `exiftool_files/` (bundled perl), which must sit beside it. |
| `kid3-cli` | audio/video tag + rating writes (Qt/TagLib) | `tools/kid3-cli/` | kid3.kde.org's 64-bit Windows zip (Qt 6), whole tree so the Qt DLLs and `plugins/` stay with it; GUI exe and handbooks dropped. The script fails if `plugins/libtaglibmetadata.dll` is absent: without it kid3-cli runs, exits 0 and writes nothing. |
| `vips` | JPEG/HEIC encode in the photo-convert pipeline | `tools/vips/` | libvips/build-win64-mxe `vips-dev-x64-all-*.zip`, its inner `bin/` (exe, DLLs and `vips-modules-*/`). |
| `dcraw_emu` | RAW (CR2 etc.) decode: mandatory, not a fallback (CR2 is a TIFF container, so `vips` alone never reaches a RAW decoder) | `tools/dcraw_emu/` | **Built from source** (LibRaw's own source tree from the pinned `LibRaw-*-Win64.zip`) with MinGW-w64, fully static, so it imports only Windows system DLLs. LibRaw's prebuilt Windows binary needs the MSVC runtime, which we would have to redistribute or make users install. OpenMP, zlib (deflate DNG only) and LCMS are off; CR2 needs none. Compiled once per LibRaw version (about 20 s) and cached. Needs `x86_64-w64-mingw32-g++` on the build machine. |
| `czkawka_cli` | perceptual similarity | `tools/czkawka/` | qarmin/czkawka's `windows_czkawka_cli.exe`. **Plain build only**: upstream publishes no `heif_raw_avif` variant for Windows. See "Known gaps". |

Each of these goes in its own subfolder, never merged into a shared one —
see "One subfolder per tool" above for why (`kid3-cli` and `czkawka_cli` in
particular both carry a `libstdc++-6.dll`, and they're not the same build).

Unlike macOS's `dylibbundler`/rpath dance, Windows resolves DLLs from the
executable's own directory by default — bundling here is "put each tool's
files in its own `bin\<tool>\`," not relocation surgery. That's a real
simplification, not a corner being cut.

## Build

On the Linux or macOS machine, from the repo root (needs `go`, `node`/`npm`,
`curl`, `unzip`, `zip`, `file`, `git`, Python 3.12+, MinGW-w64 (`brew install mingw-w64` /
`apt install g++-mingw-w64-x86-64`), and a running Docker for the first FFmpeg build
(`task colima:start` on macOS)):

```sh
task windows:zip     # fetches + stages the tools (cached), builds the web UI, cross-compiles, zips
task windows:verify  # static check of the zip (also runs inside release:windows)
```

`task windows:deps` runs just the fetch/stage step; a re-run is offline once
the downloads are cached. To upgrade a tool, edit its pin in `fetch-tools.sh`
(`fetch-tools.sh --print` shows the SHA-256 of what it downloaded, for a new
pin) and re-check that tool's layout in its `stage` block. `task windows:clean`
removes the staged tools and built zip but keeps the download cache; delete
`.cache/windows-tools/` to reclaim the ~400 MB of downloads.

`VERSION=x.y.z task windows:zip` overrides the `git describe` default. Only
`amd64` is built.

## Source archive

A release of the zip carries `tidecomb-<version>-windows-sources.tar.gz` beside
it: the source of what is inside the bundled programs, the builders' recipes and
`SOURCES.txt`, which names every component, version, license and file.

```sh
VERSION=x.y.z task windows:sources   # needs the zip; about 2 GB of downloads once
```

`sources.json` is the list. `sources.py` stops when it no longer matches what
ships: a program or DLL nothing claims, a file that differs from the pinned
download or from our ffmpeg build, a library in ffmpeg's configure line or a
toolchain version with no source listed, a new entry or version in libvips'
`versions.json`, the MXE recipes or kid3's `build.sh`, a zip with an older
`NOTICE.txt`, or any DVD or Blu-ray library name in the zip.

**Upgrading a tool** therefore means updating `sources.json`, `NOTICE.txt` and
the pin together.

### FFmpeg

Its version, source and features are shared with the container image, in
`packaging/ffmpeg/ffmpeg.conf`; a new version also goes in `NOTICE.txt`, which a
test compares. The libraries' sources are pinned in `sources.json` (the entries
with a `build` key). So what is compiled and what is offered as source are the
same files. To upgrade a library, change its `version`, URL and SHA-256 there; the next `task
windows:deps` builds again. The compiler and MinGW-w64 are Ubuntu's: when apt
moves them, the check fails until their source entries are moved too.

We now own its security updates. FFmpeg's and the codec libraries' releases are
worth a look before each Tidecomb release.

## Test on the Windows machine

Copy `dist/windows/tidecomb-<version>-windows-amd64.zip` and
`packaging/windows/verify-bundle.ps1` to the laptop (a USB stick, `scp`, or a
shared folder), then:

```powershell
powershell -ExecutionPolicy Bypass -File verify-bundle.ps1 -Zip .\tidecomb-<version>-windows-amd64.zip
```

`verify.sh` (Linux/macOS) checks that the files are present and 64-bit Windows
executables. `verify-bundle.ps1` (Windows) checks basic invocation
(`--version` etc.). Neither confirms correctness. Walk the manual checklist below
before shipping a build to the one tester who'll actually run this: the
macOS build hit a real bug where `kid3-cli` ran fine, exited 0, printed
nothing, and silently wrote no tag at all because its plugin folder was
missing — a load-only check would have shipped that. Confirm, on the real
machine:

- `ffprobe` a real video → technical metadata populates
- `exiftool` a real photo → EXIF/XMP reads
- a rating/tag edit through the dashboard on an audio or video file →
  round-trips (this is the one that silently no-ops if kid3-cli's plugin
  is missing)
- a photo-convert action producing a HEIC → confirms `vips`'s HEIC encode
  actually works, not just that `vips.exe` runs
- a real CR2/RAW file converted → `dcraw_emu` + `exiftool` produce a
  correctly-tagged JPEG
- a similarity scan including at least one HEIC and one CR2 → both are
  found (the exact case the Dockerfile's comment warns the plain `czkawka`
  build silently fails)
- first launch of the unsigned `tidecomb.exe` shows the SmartScreen wording
  documented in `README-windows.txt`, and "Run anyway" works
- connecting a phone by following `README-windows.txt` from a clean unzip: the
  account, the `start.bat` edit, the firewall question, then the app finding the
  server by itself (note whether it did, and whether a firewall rule was needed)
- `cleanup.bat` works both ways: answering `N` leaves the data alone,
  answering `Y` (after the server has actually run once) removes both
  `%AppData%\tidecomb` and `%LocalAppData%\tidecomb`, and the
  program folder self-deletes within a few seconds

Only after that: `VERSION=x.y.z task release:windows` on the build machine
(it rebuilds, re-runs the static check, and uploads the zip with `gh`).

## Known gaps

- **czkawka has no HEIC/CR2 support on Windows.** Upstream ships no
  `heif_raw_avif` build for Windows, so a similarity scan silently skips those
  formats (the Dockerfile's comment warns of exactly this). Revalidate when
  upstream adds a Windows variant; until then, say so in the user docs rather
  than leave it unexplained.
- **Windows 10 or newer is required.** The static `dcraw_emu.exe` (and the
  other MinGW tools) import the Universal C Runtime through Windows' own
  `api-ms-win-crt-*` forwarders, an OS component since Windows 10. Nothing from
  the VC++ redistributable is bundled or needed.

## A friendlier installer, if it's ever needed

`installer.iss` is a drafted, ready-to-use Inno Setup script — a real
Next → Next → Install wizard, Start Menu shortcut, and the same
ask-before-delete uninstall behavior as `cleanup.bat`, just wired through
Inno's generated uninstaller instead of a standalone batch file. **Not
currently used** — the concrete requirement for v1 (don't leave garbage
behind) is already met by `cleanup.bat` in the plain zip, without adding
Inno Setup as a second build-tool dependency. Revisit only if a tester
finds "unzip, read the README, run start.bat" genuinely confusing in
practice — not on a fixed schedule.

## Scope

`amd64` only for v1 — set `ARCH=arm64` for a Windows-on-ARM build only if a
specific tester actually has that hardware, same reasoning as the macOS
Intel build. `VERSION=x.y.z` overrides the `git describe` default, same as
every other release task in this repo.

Deferred, recorded rather than dropped: Authenticode signing (SmartScreen
reputation builds slowly regardless of paying for a cert, unlike Apple
notarization's immediate pass/fail — SignPath.io's free OSS tier is worth a
look later), a tray/service wrapper (no `start.bat` reboot survival),
MSI/WiX/winget (heavier than Inno for no benefit at this audience size).
