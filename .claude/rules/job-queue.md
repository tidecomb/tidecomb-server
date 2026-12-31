---
paths:
  - "internal/server/jobs.go"
  - "internal/server/joblog.go"
  - "internal/server/jobhistory.go"
  - "internal/server/*job.go"
  - "web/src/jobs.tsx"
---

# The Job Queue

**The Job Queue** (`internal/server/jobs.go`/`joblog.go`, `web/src/jobs.tsx`, `TC-0133`, `TC-0132`): Settings > Job Queue answers "what is running right now, and what is it saying" for the eleven kinds of long-running server-initiated work — library scan, photo conversion, component install, transcription (single and batch), batch encode-apply, video cut/smart cut, similar-media runs (`similarjob.go`, `similar:global`: admin-only start and cancel, no library scope so anyone sees it running, indeterminate `phase: scanning`, and it saves its report only on success — `TC-0156`), and scan-all (`scanalljob.go`, `scanall:global`: several libraries scanned one at a time; `libraries` carries the whole list so the ordinary per-library see/cancel rules apply, done/total count libraries, and its phases are `waiting`/`scanning_library` — **never `scanning`**, which clients read as similar's indeterminate bar), and online artwork runs (`artworkjob.go`, `artwork:global`, `TC-0228`: one slot shared by a bulk lookup and the Album art page's "Apply chosen", because the catalogs' rate limits are per server; done/total count lookup groups; a rate-limit or switched-off stop is `completed` with `summary.stopped`, a guard trip `failed`; its saved output lists the files not applied, by id; `jobs.tsx` labels a stopped run **Stopped**, leads its summary with the server's `message`, and links rows to Tools › Album art, with `?run=` once the history summary carries the run), and measuring loudness (`loudnessjob.go`, `loudness:<libid>`, `TC-0266`: started by the server after a scan, never by a request; `phase: queued` while another library is measured; see `scan-jobs.md`).

**There is no pending state anywhere in this server** (bar a queued library scan, below), so this is a read-only aggregate over eleven independent job registries, each still its own struct/lock/`begin`/`cancel` methods (finding: generalizing them was already rejected once, at `transcribejob.go:7-13`, and is not reopened here) — not an enqueue-then-drain queue, and not a seventh copy or a shared base type.

Each registry gains one `snapshot()` method copying its own **currently-running** job(s) into one wire shape (`jobView`) under its own lock; `GET /api/jobs` lists all of them sorted newest-first, `GET /api/jobs/{id}/log` tails a per-job ring buffer (real content only for `encode`/`cut`, the two kinds that shell out through `internal/remux` with `Spec.OnOutput`/`OnProgress` wired up — every other kind honestly returns empty rather than guessing at a line format it never produces), and `DELETE /api/jobs/{id}` dispatches to whichever registry already owns that job's own cancel machinery.

A job id is `<kind>:<scope>` (`encode:global`, `scan:<libid>`, `cut:<fileid>`), minted only at read time — nothing persists one.

**Omitted, never 403'd**, for a library the caller cannot read (`fileByID`'s no-existence-leak rule); `current_file` is additionally gated to `canWrite`, since it is a resolved path out of someone's library.

**Live jobs are in-memory only; finished ones persist** (`internal/server/jobhistory.go`, `TC-0152`, capability `jobs.history`): each registry's `onDone` hook — fired from `finish()` after its lock is released, and from `cancel()` for the three registries (install/transcribe/cut) that forget a cancelled job so their `finish()` no-ops — appends one summary row to the control-plane `job_history` table (append-only, `library_events`-shaped, per-kind JSON `summary`; the log only for `encode` and a smart `cut` (its stream list, chosen plan, each step and any refusal reason — `cutSummary.plan` records the plan), and `artwork` (the files not applied, by id, with the reason), each saving its whole ring to the sibling `job_history_log` table, read via `GET /api/jobs/history/{id}/log` — every path deleting `job_history` rows must then call `deleteOrphanJobLogs`, see the plan's amended "No logs in v1"), returned as `history` beside `jobs` and cleared by `DELETE /api/jobs/history` (only rows the caller could cancel).

The three batch registries and `loudness` need a `cancelled` flag set in `cancel()` because their worker finishes with `nil` after a cancel.

Every `begin()` takes a `jobActor` (display attribution only — access stays library-based; the scheduler passes `scheduledActor`).

Retention is global, admin-set in days (`job_history_enabled`/`job_history_days` settings, default 7), enforced on read, by the daily `history_prune` job and immediately on PATCH.

Scan-all's ordered library list is the one thing that looks like pending state, and is not: it is a cursor inside one running job, forgotten on restart like every live job — nothing is enqueued anywhere the server would drain or recover.

The one real exception, with the loudness job's identical wait, is a **queued library scan** (`scanGate`, `TC-0184`): accepted, shown as a `scan:<libid>` job with `state: running` and `phase: queued` until another library's scan finishes. It is in-memory only — a restart forgets it like every live job — and cannot be cancelled, since no scan can.

It is recency, not resumability: a persisted *run-state* `jobs` table (resume after restart, e.g. a mass RAW conversion) is still future work.

⚠️ **"Queue" is never used unqualified anywhere in this feature** — `web/src/queue.ts` already names the unrelated *playback* queue (a still-open companion item renames it `playbackqueue.ts`) — so the section id, routes and endpoints all say `jobs`, and the one user-facing label is "Job Queue", deliberately beside Server/Maintenance in the nav (**Maintenance = scheduled jobs, Job Queue = on-demand ones**).

Not admin-gated: a non-admin with write access on a library can start an encode and must be able to see and cancel it.
