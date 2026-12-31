---
paths:
  - "internal/scan/**"
  - "internal/editlist/**"
  - "internal/mp4tags/**"
  - "internal/loudness/**"
  - "internal/db/loudness.go"
  - "internal/server/scanjob.go"
  - "internal/server/loudnessjob.go"
  - "internal/server/scanalljob.go"
  - "internal/server/diagnostics.go"
  - "internal/server/repair.go"
  - "internal/db/events.go"
  - "web/src/repairfile.tsx"
---

# Scans, diagnostics, media integrity and Repair

**Scans run detached** (`internal/server/scanjob.go`): the POST takes a `{"mode": "pending"|"verify"|"all"}` body selecting the tier, returns `202` with the job, and runs it under the *server's* lifetime context (not the request's) so a client disconnect can no longer cancel a multi-minute rebuild while shutdown still can; `GET /api/libraries/{id}/scan` reports live phase/progress for the dashboard's polling.

One scan per library (a second POST, or a `DELETE` of a scanning library, is `409`); job *progress* is in-memory and per-process, but scan *outcomes* persist (see Scan diagnostics).

**Library scans run one at a time, server-wide** (`scanGate` in `scanjob.go`, `TC-0184`): `(*Server).run` waits at a strict-FIFO gate before the walk and holds it through the metadata phase, so dashboard, scan-all, scheduled and maintenance scans all serialize — side by side they only fought over the disk and the database's one writer. A waiting scan is **already registered as running** with `phase: queued`, which is what makes every `scans.running(id)` guard (convert, transcribe, encode-apply, cut, delete, a second POST) treat its library as busy with no change of its own — don't give a queued scan its own state or those guards silently stop covering it. A shutdown while queued finishes the job with an error and never walks. The gate is not what keeps concurrent writes safe — `_txlock=immediate` in `db.Open` is; don't drop either on the strength of the other.

Scheduled scans run through the same path (`internal/server/scheduler.go`, `go doc ./internal/schedule`).

**Scan all** (`internal/server/scanalljob.go`, `POST`/`GET /api/libraries/scan`, capability `scan.all`) scans a list of libraries **one at a time** as one job: each library is an ordinary inline `(*Server).run` under the same lock and conflict guards (`scanBlocker`, shared with `handleLibraryScan` so the two cannot disagree), and before each one it waits while **any** library scan is running; `maintenance.runScan` in turn returns `errJobSkipped` while a scan-all runs, so the two sweeps never interleave. Offline, removed, busy or already-scanning libraries are **skipped with a reason**, not failed. Cancel is **stop after the current library** — it closes a channel, never cancels the scan's context, because a single scan has no cancel.

**Loudness** (`internal/loudness`, `internal/scan/loudness.go`, `internal/server/loudnessjob.go`, capability `audio.loudness`, `TC-0266`): after every successful scan `(*Server).run` starts a job that measures the library's audio files with no `loudness` record. It decodes whole files, so it is **never a phase of the scan and never runs under `scanGate`**; it has a gate of its own, and conflicts with nothing. `tidecomb scan` does the same after its last library.

The record is top-level in the document, beside `audio`, because every re-extract replaces that subdocument. **Any status counts as done** (`measured`, `silent`, `unreadable`), and clearing the record is the only way to have a file measured again, which is how `SelectAll` does it. Never record `unreadable` for something that may be the machine's fault (an unplugged drive, a killed ffmpeg): nothing would retry it.

⚠️ **After writing a file, pick the re-read by what the write did.** `scan.RefreshFile` keeps the loudness and is for the server's own tag, artwork, chapter and subtitle writes. `scan.RefreshReplacedFile` drops it when `csig` moved, and is for a cut, a repair, a conversion, a metadata restore, and a re-read of a file somebody may have replaced. A scan drops it when the file's signature *as found*, before the scan's own writes (tag normalize, date backfill), is not the stored one. Known gap: a file replaced outside the server and then tag-edited here before any scan keeps the old numbers.

**Scan diagnostics** (`internal/server/diagnostics.go`, `TC-0015`): a scan used to report only `N failed`, which named no file and gave no reason.

Extraction failures now carry the underlying tool's own message (which is why `mediainfo.Probe` runs `ffprobe -v error`, not `-v quiet`, and `photometa` drops `-q` — a silenced tool leaves nothing but `exit status 1`), stream out through `scan.MetaOptions.OnFailure`, and are recorded in the control-plane `library_events` table.

`GET`/`DELETE /api/libraries/{id}/events` are gated on `canWrite` (library admin), deliberately stricter than scan status.

Per-library opt-out is `libraries.diagnostics` (`errors`|`off`, empty = `errors`); `off` means *no* history — a scan of an opted-out library also purges what earlier scans left.

Per-file `extract_failed` rows are replaced each scan (they describe the library now); `scan_done`/`scan_error` accumulate, capped by the library's configured retention (`Store.ApplyEventRetention`, applied both at the end of a scan and by the scheduler's `log_prune`).

**Conditions are not incidents** (`TC-0231`): `media_incomplete`, `trailing_data`, `edit_list_replays` and `backfill_failed` (`db.ConditionEvents`) describe a file as it is, are retracted only by a clean re-check of that file (or the file leaving the index, or a Clear), and are **exempt from retention** — neither cap removes them nor counts them. An ordinary scan never re-checks an untouched file, so a capped finding would vanish while the damage stayed. They need no cap: one row per file per kind. A new condition event joins `ConditionEvents`; it joins `db.DamagedEvents` (the Repair-file set) only if Repair file is its remedy.

**The damaged-files overview** (`GET /api/libraries/damaged`, `handleDamagedFiles`, `Store.ListDamaged`) merges `DamagedEvents` across every library the caller `canWrite`, one item per file (`files` counts files, not rows), errors first, capped at 500 with the true total. A library with diagnostics off goes in `not_recorded` (it cannot be called clean); an offline library is included and marked. Don't build it on `CountEvents`, which counts every event by level.

**Media integrity** (`internal/scan/integrity.go`, `TC-0027`): a truncated file is invisible to every other layer — ffprobe reads the intact headers and reports a duration the file cannot deliver, so extraction *succeeds* and the file sits indexed, searchable and half-playable.

The scan now compares each MP4's declared box chain against its actual size (`mp4tags.MissingBytes`, box headers only) and reports `media_incomplete` — **not** an `extract_failed`, and counted separately as `meta_incomplete`, precisely because the file reads fine.

It runs in **both tiers, for different damage**: truncation moves `size`, half the stat witness, so a file damaged *after* indexing is already pending and is checked in `extractAV` (which also skips the tag-normalize remux on a damaged file — no write path may touch truncated media); a file *already* truncated when first indexed has a witness that never drifts and a `csig` computed from the truncated bytes, so only the `--verify` sweep can ever find it, and it is checked there on the files whose signature still matches.

`scan.shortfall` gates on the first box header being one a container actually starts with — `MissingBytes` reads the leading 4 bytes as a box length, so any text file "declares" a ~1.8 GB box, which is harmless for the tag writer but would accuse healthy files here.

**`mp4tags.Inspect` is the scan/Validate verdict, not `MissingBytes`** (2026-09-26): 19 of 30 real `media_incomplete` findings were complete files with 10–128 bytes of junk appended (text, a stray XMP packet), which `MissingBytes` reads as a box header claiming up to ~1 GB.

`Inspect` walks the sample tables (stco/co64+stsc+stsz+stts) and reports junk after complete media as `TrailingJunk` → the `trailing_data` event (`warn`, nothing missing), and real truncation as `Missing` + `MissingSeconds` (playing time lost; 0 when `moov` itself is cut off).

`shortfall` is truncation only, so upload commit no longer refuses a junk-tail file.

**`tagwrite` deliberately keeps the strict header-only `MissingBytes`** (it must still refuse a junk-tail file and detect a torn write), which is why junk blocks rating edits until Repair strips it.

`media_incomplete` is the one per-file event **not** cleared per scan: it is retracted only by a scan that re-checked that same file and found it whole (which is why the check reports whole files too), or a nightly pending scan would wipe what a sweep found.

The same check also flags an MP4 **edit list that plays the same media more than once** (`edit_list_replays`, `internal/editlist`, `TC-0161`): ffmpeg honors it literally, so such a file reads — and any encode or remux writes — at 2×, while `mvhd`, the index and macOS all report the true length.

It retracts on the same rule, gated on `Incomplete.EditListChecked` so Refresh/restore-metadata (which don't look) can't clear it, and a flagged file skips the scan's tag-normalize remux.

The remedy for all three findings is **Repair file** (`GET`/`POST /api/files/{id}/repair`, `internal/server/repair.go`, user docs `docs/user/repair.md` + `scanning.md`), applied in order: `trailing_data` copies the bytes before the junk; `truncated` is `scan.TrimTruncated`, a `remux.Run` stream copy with `-fflags +discardcorrupt` (without it ffmpeg copies the half-sample at EOF and the file ends in a decode error), `-map 0 -dn` (hint/timecode tracks can't be muxed), verified whole and of the length the tables predicted in `Fixup`, written to a separate `.tcrepair-` file and committed the way the cutter's "Save cut" does — original `trash.Retire`d, then the copy renamed into place — because it rewrites the whole file (the maintainer's call: keep that original); `edit_list_replay` is `editlist.Repair`, which drops exact-duplicate elst entries and pads the freed bytes as a `free` box so no size or chunk offset moves.

The in-Go repairs share `replaceViaCopy` (a synced `.tcrepair-` copy renamed over the original), because a repair can change the file's length; what may be written in place is in `go doc ./internal/mp4tags`.

`DeepChecked` guards `trailing_data` and `edit_list_replays` alike.

`PurgeStale` now also deletes a library's per-file `library_events` whose id is no longer indexed anywhere, in the same transaction (a vanished file's finding used to stay on the library page forever).

⚠️ **Do not reintroduce `-ignore_editlist` on ffmpeg calls** — tried and backed out 2026-09-26: a standing rule for every call site for a handful of old files, and demuxer-wide, so it also drops legitimate start offsets.
