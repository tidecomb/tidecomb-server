---
paths:
  - "internal/server/refresh.go"
  - "internal/server/validate.go"
  - "internal/server/restoremeta.go"
  - "web/src/refreshfiles.tsx"
  - "web/src/validatefiles.tsx"
---

# Refresh, validate and restore metadata

**Refreshing metadata** (`internal/server/refresh.go`): `POST /api/files/refresh[/summary]` re-reads selected files' metadata straight from disk — the batch convention, `scan.RefreshPhotos` for photos (batched exiftool) and `scan.RefreshReplacedFile` per id for video/audio (no batched ffprobe form; it is `RefreshFile` that also drops a changed song's measured loudness, see `scan-jobs.md`) — for the one case a scan's own witness cannot help with: a file manually replaced or repaired (e.g. restored from a backup after a `media_incomplete` finding) with its mtime and size preserved, so an ordinary scan never notices it changed and a `--verify` sweep of the whole library is more than the situation calls for.

`scan.RefreshFile` now returns the same completeness verdict `extractAV` computes internally rather than discarding it, so a repaired file's stale `media_incomplete` event retracts through a per-library `recorder` the same way a `--verify` sweep's would; a still-broken file is reported `updated`, not `failed` — consistent with `media_incomplete` never folding into extraction failure elsewhere.

Reached from the dashboard's selection-bar dropdown ("Refresh metadata from file…", `web/src/refreshfiles.tsx`), the same two-step summary→apply modal every other bulk action uses.

Two siblings (`TC-0157`): **Validate** (`POST /api/files/validate[/summary]`, `scan.ValidateFiles`) is the verify tier for a selection — re-reads only files whose witness (against a *live* stat) or `csig` moved, checks the rest for truncation; **Set file metadata from database** (`POST /api/files/{id}/restore-metadata`, detail page only) writes the tags/chapters the record still holds back into a file an outside tool stripped, then `RefreshReplacedFile`s so the record matches.

⚠️ It only works **before** anything re-reads the replaced file — a re-encode moves the size, so the next scan (or Validate/Refresh) re-extracts it and `fieldSet.put` unsets every tag the new file lacks.
