# Windows packaging (portable zip)

Packages the **server** (`tidecomb.exe`) as a portable zip for Windows — no
installer, no Docker Desktop, no Linux VM. Built and bundled on a real
Windows machine (not cross-compiled blind from macOS), because the bundled
tools below need a real test loop the same way the macOS DMG's Helpers do.
Full rationale: `TC-0041`.

## Layout

```
packaging/windows/
  deps.ps1                installs Go/Task/Git/Node.js + ffmpeg via winget (idempotent),
                             prints manual-download steps for the rest
  build-zip.ps1        assembles tidecomb.exe + bundled tools into the zip
  verify-bundle.ps1     sanity-checks the bundled tools actually run
  start.bat              end-user launcher (copied into the zip)
  cleanup.bat             end-user uninstall/cleanup (copied into the zip)
  README-windows.txt       end-user instructions (copied into the zip)
  NOTICE.txt               license/no-redistribution notice (copied into the zip)
  installer.iss             Inno Setup script — drafted, not currently used
                             (see "A friendlier installer, if it's ever needed" below)
  tools/                   NOT committed — bundled tool binaries staged here (winget
                             tools by `task windows:deps`, the rest by hand), gitignored
                             the same way dist/ is. One subfolder per tool — see below.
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

| Tool | Role | Stage into | Source |
|---|---|---|---|
| `ffmpeg`, `ffprobe` | chapters, video technical metadata | `tools\ffmpeg\` (staged automatically) | `task windows:deps` runs `winget install Gyan.FFmpeg`, then copies `ffmpeg.exe`/`ffprobe.exe` from wherever winget put them on `PATH` into `tools\ffmpeg\` itself — winget only installs for the local machine, it doesn't stage into the zip, so `deps.ps1` does that copy. Static "full" build, no separate DLLs. |
| `exiftool` | EXIF/XMP read; carries metadata onto RAW-converted output | `tools\exiftool\` | exiftool.org standalone Windows exe — rename `exiftool(-k).exe` → `exiftool.exe`. No Perl needed, unlike the macOS build. |
| `kid3-cli` | audio/video tag + rating writes (Qt/TagLib) | `tools\kid3-cli\` | official portable 64-bit zip, kid3.kde.org — unzip the whole thing so its Qt DLLs stay with it; run with `--portable`. **Confirm the TagLib metadata plugin is present** — that's what actually reads/writes tags; see the macOS PlugIns lesson below. |
| `vips` | JPEG/HEIC encode in the photo-convert pipeline | `tools\vips\` | official `vips-dev-w64-all-x.y.z.zip`, github.com/libvips/build-win64-mxe releases — copy the zip's inner `bin\` folder's contents (that's where `vips.exe` and its DLLs actually are). Confirm the "all" variant's HEIC encode works. |
| `dcraw_emu` | RAW (CR2 etc.) decode — mandatory, not a fallback (CR2 is a TIFF container, so `vips` alone never reaches a RAW decoder) | `tools\dcraw_emu\` | LibRaw's own releases — **not yet verified in this pass**, check before relying on it |
| `czkawka_cli` | perceptual similarity | `tools\czkawka\` | github.com/qarmin/czkawka releases, v12.0.1 (final release upstream). **Must be a `..._heif_raw_avif_...` build** if one exists for Windows — the plain build silently skips every HEIC and CR2, per the Dockerfile's own comment. If Windows only ships the plain variant, similarity search over those formats will silently return nothing; document that gap rather than ship it unexplained. |

Each of these goes in its own subfolder, never merged into a shared one —
see "One subfolder per tool" above for why (`kid3-cli` and `czkawka_cli` in
particular both carry a `libstdc++-6.dll`, and they're not the same build).

Unlike macOS's `dylibbundler`/rpath dance, Windows resolves DLLs from the
executable's own directory by default — bundling here is "put each tool's
files in its own `bin\<tool>\`," not relocation surgery. That's a real
simplification, not a corner being cut.

## Build

**On the Windows laptop** (the DMG's Phase-1/2 split doesn't apply here —
there's no cross-compile-only phase worth doing separately, since the whole
point is a real test loop on real hardware):

```powershell
task windows:deps    # winget install go, task, git, node.js (npm), ffmpeg
                      # (idempotent — safe to re-run); stages ffmpeg into
                      # tools\ffmpeg\; prints manual-download steps for the
                      # rest into packaging\windows\tools\
task build:web        # embed the dashboard
task windows:zip       # cross-compiles tidecomb.exe, stages tools\, zips
task windows:verify      # sanity-checks each bundled tool actually runs
```

`windows:deps` bootstraps the build toolchain (Go, Task, Git, Node/npm) and
the one runtime tool winget packages (ffmpeg) — it checks each command on
`PATH` first, so it's safe to run again after installing some of these by
hand. ffmpeg is also copied from wherever it resolves on `PATH` into
`tools\ffmpeg\`, since winget only installs it for the local machine and
doesn't stage it into the zip on its own. If `go`/`task`/`git`/`npm`/ffmpeg
still don't resolve (or ffmpeg didn't get staged) right after it runs, open a
new shell and run `task windows:deps` again — PATH changes from a fresh
winget install don't apply to the shell that ran the installer.

`windows:verify` only checks presence + basic invocation (`--version` etc.)
— it does **not** confirm correctness. Walk the manual checklist below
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
- `cleanup.bat` works both ways: answering `N` leaves the data alone,
  answering `Y` (after the server has actually run once) removes both
  `%AppData%\tidecomb` and `%LocalAppData%\tidecomb`, and the
  program folder self-deletes within a few seconds

Only after that: `task release:windows`.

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
