---
paths:
  - "internal/photoconvert/**"
  - "internal/server/convert.go"
  - "internal/server/convertjob.go"
  - "internal/nice/**"
  - "web/src/convertfiles.tsx"
---

# Converting photos

**Converting photos** (`internal/photoconvert`, `internal/server/convert.go`, `TC-0024`): `POST /api/files/convert[/summary]` re-encodes selected **photos** (kind, never library type) to HEIC or JPEG, retires the original into the same `.tc-trash/`, and repoints the existing record (`FileIDByPath` → `MoveFile` → `RefreshFile`) so the id — and every collection membership keyed by it — survives a change of extension that `csig` move detection can never match.

It is the **only lossy action** in the app (a develop, not a copy), so it is user-driven, previewable, and refuses a file already in the target format or whose target name is taken.

The encoder is a `Backend` **exec'd, not linked** — `vips` on Linux, `sips` on macOS, chosen by `photoconvert.Selected` (a var, so tests substitute a fake); `Supports(Format)` **encodes an 8x8 test image** rather than checking which operations libvips registered — libheif's plugins split by direction (libde265 decodes, x265 encodes), so a build reports `heifsave` and then fails every save with "Unsupported compression"; the `Dockerfile` installs `libheif-plugin-x265` and makes the same functional assertion at build time.

On the vips path **RAW is always developed by `dcraw_emu` first** (`-Z -`, to stdout — `-Z` takes a suffix rule, not a path), never handed to libvips: CR2 *is* a TIFF container, so content sniffing picks `tiffload` and either errors or silently encodes the wrong IFD, whatever delegates the build has; `exiftool -TagsFromFile` then carries EXIF/XMP onto the result, since dcraw writes a bare TIFF and the photo would otherwise index with no date, camera or GPS.

**The API's `quality` is perceptual (JPEG-like) and every backend translates it** (`internal/photoconvert/quality.go`): libheif has no quality scale — it turns the number straight into an x265 CRF (`(100-q)/2`), so an unmapped 85 asks for CRF 7.5 and produced a 15 MB HEIC from a RAW whose in-camera JPEG was 1.6 MB.

Never pass a caller's quality to an encoder unmapped.

Conversions run **parallel but polite**: a bounded worker pool (`--convert-workers`, default half the cores capped at 8) with the **DB half serialized** behind `reindexMu` (a concurrent reindex once hit SQLITE_BUSY — which, being only a warning, silently left converted files whose records still pointed at the original path; write transactions are `BEGIN IMMEDIATE` since `TC-0184`, and the lock stays so one conversion's lookup, move and refresh never interleave with another's), and every heavy helper exec'd through **`internal/nice`** (`--nice`/`$TIDECOMB_NICE`, default 10, also covering `czkawka_cli`) so a multi-hour pass yields to whatever else the machine runs.

Unlike every other bulk action it is **asynchronous** (`internal/server/convertjob.go`): `202` + a job, polled at `GET /api/files/convert`, one pass **server-wide** (a second is `409`) since converting is CPU/disk-bound.

**Convert and scan exclude each other in both directions** — a walk mid-pass would index a converted file as new before the pass repoints the record, destroying the id; the job names its libraries so an unrelated one is not held up, and a scheduled scan that hits this skips *without* recording a run.
