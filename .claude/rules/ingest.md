---
paths:
  - "internal/staging/**"
  - "internal/db/uploads.go"
  - "internal/db/devicetokens.go"
  - "internal/server/uploads.go"
  - "internal/server/uploadcommit.go"
  - "internal/server/placement.go"
  - "internal/server/ingestgate.go"
  - "internal/server/devicetokens.go"
  - "internal/server/auth.go"
  - "internal/scan/ingest.go"
  - "web/src/uploadfiles.tsx"
---

# Ingest and uploads

**Ingest is resumable upload sessions into staging, then a commit that places and indexes the file** (`internal/staging`, `internal/db/uploads.go`, `internal/server/uploads.go`, `TC-0040`).

An upload is **two halves that are not interchangeable**: the bytes at `<library>/.tc-staging/<session-id><ext>`, and the `upload_sessions` control-plane row saying what those bytes are supposed to be.

Nothing on disk records that a client has sent 3 GB of a 4 GB video, so the offset, declared size and declared csig are authoritative and unreproducible — the same argument `job_runs` makes.

Staging lives **inside the library** so commit can be an atomic same-filesystem rename (under `--data-dir` it would be an `EXDEV` copy that can tear), is **dot-prefixed** because the scan walk skipping dot directories is the only thing keeping a half-uploaded file out of the index (**a partial file has a valid `csig` over partial bytes**, so indexing one lets `reconcileMoves` rewrite a live record onto it), and keeps a **real extension** because `KindForExt` selects the extractor from it and the CR2-is-a-TIFF lesson rules out sniffing.

**The walk/trash invariant now names two directories** — anything making dotfiles indexable must exclude `.tc-trash` *and* `.tc-staging`; `trash.Rel` and `config.ValidateLibrary` both refuse staging, and `remux.SweepOrphans` has a test naming it (a paused upload's file is old *by design*, so the age-based temp sweeper is the one thing guaranteed to delete the wrong thing — hence a separate `upload_sweep` job keyed on `expires_at`).

`staging.SafeExt` is a **security boundary**: the filename is client-supplied and only a short alphanumeric extension reaches the disk, while the session id is the filename, which also makes concurrent uploads of identically-named files free.

**`layout.Render` appends `Fields.Ext` raw** (`layout.go:119`) after scrubbing every other segment, and `fsmove.Reserve` joins the result to the library root with no containment check — so a `rel` carrying `..` would escape.

It was never exploitable (every caller sets `Ext` from `filepath.Ext`, which cannot return a separator) but `Render` relied on a caller invariant it neither stated nor enforced.

**Closed 2026-08-20 in two layers**: `Render` now *rejects* an `Ext` carrying a separator, `..` or a control character (`ErrBadExt` — rejecting, not rewriting, because an extension must survive byte for byte and silently rewriting one would move a real file), and **`fsmove.Reserve` refuses a `rel` resolving outside its root** (`ErrEscapesRoot`), checked before the placeholder is created since the reservation itself writes a file.

`Reserve` is the one choke point organize, move and trash all place files through, so the containment check belongs there rather than in each caller.

See `TC-0040`.

Offsets: `Content-Range` required and unsized forms refused, a disagreeing start is `409` carrying the true offset (a guessing client is how a file gets a hole that every header check calls healthy), `AdvanceUploadSession` writes an absolute count guarded by the expected offset so a retried chunk is idempotent, and **fsync precedes the offset write**.

`DeleteLibrary`'s hand-purge list gains a fifth entry.

**Commit shipped 2026-08-22** (`internal/server/uploadcommit.go`, `internal/server/placement.go`, `internal/server/ingestgate.go`, `internal/scan/ingest.go`, `TC-0033`), and `files.upload` is advertised with it.

`POST /api/uploads/{uid}/complete` verifies length, then signature, then MP4 completeness, then dedupes on csig+size (a duplicate is a **200**, not an error — to a backup client "you already have this" is success), extracts metadata, places the file, and writes the record **on disk first, then the DB** (the mirror of `delete.go`'s argument).

The witness (`meta_mtime`/`meta_size`) is stamped from the *post-placement* stat or the next scan re-runs exiftool over everything just uploaded, and `last_seen` is `time.Now().UnixNano()`, the unit `scan.Scan` mints generations in.

**Where a file lands is the library's policy, not the client's**: `upload_placement` renders `structure` and falls back to `inbox_path` (default `Inbox/`) whenever `layout.Missing` reports a token the metadata cannot fill — because rendering anyway produces `Unknown Year/`, a real directory indistinguishable from a deliberate one, one per unfilled token, and a camera roll is mostly such files.

A library with no template uses the inbox too, so the old `no_structure` refusal is gone from this path; a client that *does* know its destination sends `dest_dir`.

**`Inbox/` is the opposite of `.tc-staging/`** — visible, indexed, browsable, meant to be tagged and organized out of — and **organize now sends untagged files there too** (`to_inbox`, applied with `planned` via `moveActionable`), which changed a shipped action's results: the first run on an existing library moves files out of `Unknown *`, so the summary states the count first.

`scan.ExtractInto` is `RefreshFile`'s counterpart for a file with no record and writes nothing, because the destination depends on the metadata it returns; it **suppresses the tag-normalize remux** (`ExtractOptions.Normalize`) since rewriting a 4 GB video on a request goroutine is unbounded work the next scan can do.

`internal/server/ingestgate.go` is a per-library `RWMutex`: the commit takes the read lock around placement+indexing only, the scan **walk** and a convert take the write lock, and scan wins for free (a waiting writer stops admitting readers).

⚠️ **The original rationale for that interlock was wrong** (corrected in `TC-0033`, Ingest: placement, commit, and the inbox) — `PurgeStale` is `last_seen < generation` and a commit stamps *now*, so the row survives; the real races are a walk indexing the just-renamed file and a convert overwriting it.

The first exposed a **latent `PutFile` bug**, now fixed with a regression test: its upsert kept the row's `id` column but took `doc.id` from the caller, leaving the two disagreeing when every collection membership is keyed on the column.

**Device tokens shipped 2026-08-22** (`internal/db/devicetokens.go`, `internal/server/devicetokens.go`, `auth.go`), because a phone had only a person's session cookie (then 30 days, not renewed) or the global-admin static token — neither right for a background `URLSession` the OS replays hours after suspending the app.

`Authorization: Bearer tcd_<id>_<secret>`, **dispatched on the `tcd_` prefix before** the static token's constant-time compare, so that path is byte-for-byte unchanged.

Authorization is **derived from the owning user's roles at each request, never frozen** (revoking a user's library access revokes their devices'), then narrowed twice: `admin` is **always** false even for a global-admin owner, and scope `ingest` is **not** `canWrite` (which would include delete).

⚠️ **The scope is an allow-list at route registration (`authIngest`), not a check inside `canRead`/`canWrite`** — threading scope through the permission helpers would leave all fifty-odd other routes safe only until someone forgot one, whereas a route that does not say `authIngest` accepts no device token at all.

Six routes opt in (the five upload routes, `files/dedupe`, `GET /libraries`); **minting a token is deliberately not one**, and `/stream`, `/thumb` and `/view` are excluded so a lost phone cannot exfiltrate a library.

⚠️ **`last_used` is coalesced in memory and flushed by `session_sweep`** — one PATCH per 8 MiB means a write here would sit in front of every upload chunk, the shape `eventsink.go` forbids; tokens ride that job rather than a new one because they expire the same swept way sessions do.

Tokens die with their owner, their owner's password, "sign out everywhere", and `DeleteLibrary` (a **sixth** hand-purged table).

`upload_failed` is the only ingest **event** — no `upload_succeeded`, since 5,000 photos would be 5,000 rows.

**Volume is metrics, not events**: `tidecomb_media_bytes_received_total{library,kind}` beside `bytes_sent` (counted **per chunk**, so a 4 GB upload shows movement before it finishes) and `tidecomb_media_uploads_total{library,result}` over committed/duplicate/failed — outcomes rather than failures only, because a duplicate is the *expected* result of a repeat backup and an error rate against committed-only would climb nightly on a healthy server.

Both fold into `library_daily` (`bytes_recv`, `uploads`; a duplicate counts its bytes but not its upload) and the dashboard's activity view.

⚠️ **`metrics.knownEvents`/`knownJobs` bound the label values, and a name missing from them is silently counted as `"other"`** — logged and in `library_events`, invisible in the metric meant to alert on it.

That happened to `temp_swept`, `upload_failed` and the `upload_sweep` job, because the comment claiming a test kept the lists in step with `telemetry`/`db` was describing a test that did not exist.

`TestKnownEventsCoversTheVocabulary` now parses those packages' constants and fails on drift both ways; **add a new event or job name to the metrics list in the same change**.

**The dashboard is the first upload client** (`web/src/uploadfiles.tsx`, reached from the topbar Upload button): it opens a session, PATCHes chunks driving its loop off the **server's** reported offset (a 409 resyncs — a guessing client is how a file gets a hole every header check calls healthy), then commits, one file at a time.

Its folder picker is the point of the dialog: empty means "apply the library's placement policy", a chosen folder overrides it for those files — the thing a browser can do and a share sheet cannot, which is why `dest_dir` is optional rather than absent.

**Operating it**: `GET /api/device-tokens/all` (admin) lists every device with its owner, `DELETE /api/device-tokens/{id}` revokes (owner or admin, since a device needing revocation is usually one its owner lost), and **both listings flush the coalesced `last_used` before reading** — `session_sweep` writes it daily, which cannot answer "is this device still talking to my server".

The full ingest design lives in the tracker, not here (`TC-0040`, upload sessions and staging).
