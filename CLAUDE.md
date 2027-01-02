# CLAUDE.md

Guidance for AI coding assistants (and a quick orientation for people) working in this repository.

## Scope: this repo vs. the native clients

This repo is the **server + web dashboard**: a Go backend with embedded SQLite, and a React/TypeScript
frontend in `web/`. The **native clients are separate repositories** (Android and Apple) that share no
code with this one; `docs/developer/openapi.yaml` is the single source of truth for the HTTP contract
between them. A request describing **mobile-style UI** (a bottom navigation bar, touch gestures, "the
embedded player") almost certainly targets a native client, not `web/`. Confirm the target repo before
editing.

Docs are split by audience: `docs/user/` is for people running the server (setup, deployment, usage);
`docs/developer/` holds only the HTTP contract (`openapi.yaml`); the other standing references for contributors (architecture, data model, building, releasing, discovery, access, metadata editing) live in the tracker's `docs/developer/`. Neither contains dated, point-in-time
documents such as design plans or incident write-ups.

**The tracker is private.** `TC-nnnn` ids, here and in rules and code comments, point into it. If you
don't have it, don't go looking: work from the code, the package docs (`go doc`), `.claude/rules/` and
`docs/`, and ask in a GitHub issue when a reason is unclear. The native client repositories are private
too; `openapi.yaml` is what a change here has to honor.

## Commands

**`Taskfile.yml` is the entry point** (`task` with no args lists everything). Prefer these over
hand-rolled equivalents; they encode the conventions:

```sh
task test                    # go vet + full suite (SQLite embedded, no DB service)
task image:test              # the suite inside the container image (:remote for the other arch); tests HEAD
task smoke:web:image         # the browser checks, served from the image (smoke:web uses the local build)
task build                   # frontend + binary with embedded dashboard
task run                     # build + serve on the host at :8081 against repo-local test libraries
task security                # govulncheck + Trivy + Checkov
task release:check           # first step of a release: Go, vulnerabilities, newer pins (builds nothing)
```

**What ships is the image, so that is what has to pass.** `task test` uses whatever media tools the machine
has. For a change to Go code, the `Dockerfile` or `packaging/`: commit, run `task image:test`, and push only
when it passes. Never explain away a local failure as a missing or older tool without that run, and read
the skip list it prints: a skipped test proves nothing.

`tidecomb serve` runs background maintenance (scans, log cleanup, sweeps) on a timer:
`--maintenance-hour` (default 3, `$TIDECOMB_MAINTENANCE_HOUR`), or `--no-maintenance`. A test that
builds a server must pass `Maintenance: MaintenanceOptions{Disabled: true}` so no ticker fires under it.

Ports are deliberate: **:8080** is the image default (what `npm run dev` proxies to),
`docker-compose.yml` serves the LAN on **:5831**, and `task run` uses **:8081** so a host build never
collides with a running instance. To exercise a change, use `task run` (test libraries) rather than a
deployed instance that holds real libraries and a live database.

Lower-level equivalents:

```sh
go build -o tidecomb ./cmd/tidecomb      # build the CLI (embeds web/dist if built)
go test ./internal/scan -run TestScanLifecycle   # single test
go vet ./... && gofmt -l $(git ls-files '*.go')   # lint; gofmt must report nothing
cd web && npm run build      # frontend only (tsc --noEmit && vite build)
cd web && npm run dev        # frontend dev server, proxies /api to :8080
```

Runtime dependencies are exec'd, not linked; install steps and the optional ones are in
`CONTRIBUTING.md` (Building from source). Traps: `ffprobe`/`ffmpeg` also do
**video chapter editing** by stream-copy remux (`internal/chapterwrite`); `exiftool` is for photo files
only; `kid3-cli` writes descriptive tags and rating into video files, in place **only** once the file has
padding beside its tags, which is every write after its first (see `TC-0194` (Editing metadata) and
`go doc ./internal/mp4tags`); HEIC decode needs `heif-thumbnailer` **or** `heif-convert` plus the
`libde265` plugin, which containers must install explicitly. The frontend must be rebuilt
(`npm run build`) before `go build` for UI changes to be embedded; the binary serves `web/dist` via
`go:embed`.

## Architecture

Design rationale is in `TC-0192` (Architecture and design decisions). The essentials:

- **Single binary `tidecomb`** (cobra). Container conversion is a deliberate user action only
  (`tidecomb convert`); nothing converts during a scan. **There is no config file**: libraries live in
  the SQLite `libraries` table. **Library type and file kind are separate**: never key per-file behavior
  off the library type.
- **The DB has two halves with different lifecycles** (see `internal/db/schema.go`). The **derived
  index** (`files` + `files_fts` + triggers) is rebuildable from a rescan, and a `PRAGMA user_version`
  bump reshapes *only these* tables. The **control-plane** tables (`libraries`, `users`, `sessions`,
  `settings`, `collections`) hold authoritative state, are `CREATE TABLE IF NOT EXISTS`, and are **never
  touched by a version bump**. Never add a migration framework, never move authoritative state into the
  derived half, and **never destroy a record id in an upgrade**: `collection_items.file_id` references
  `files.id` and that membership lives only in the DB. A new generated column is a guarded in-place
  `ALTER`, never a bump; see `TC-0193` (Database design) (Schema versioning).
- **Database access** is `*db.Store` typed methods (`internal/db`, embedded pure-Go SQLite, one JSON
  document per file); no caller builds SQL except `search.BuildWhere`, a **pure function returning a
  WHERE clause + args**, unit-tested without a DB. Keep it that way. Full-text search is FTS5.
- **Scan pipeline** (`internal/scan`): walk, upsert, `reconcileMoves`, purge, then metadata for pending
  files only; extraction is dispatched per **file kind**, not per library. The walk **skips any
  dot-prefixed directory**, which is the only thing keeping the library's own `.tc-trash/` out of the
  index.
- **Change detection is a three-tier ladder, and `csig` is not part of it**: a file is pending when its
  stat **witness** (`meta_mtime` + `meta_size`) has drifted. **Do not add ctime or inode to the
  witness.** All write paths preserve mode and deliberately let mtime advance.
- **Date backfill is resolved per file kind, never per library type.** Audio-kind files are not
  backfilled from mtime unless a library override says `always`; a failed backfill write is the
  `backfill_failed` event. Read `go doc ./internal/dateset` before touching it.
- **`internal/mp4tags` exists because ffprobe cannot see the MP4 `rate` (star rating) atom**: do not
  "simplify" extraction to ffprobe-only. Only `tagwrite`, and a rotation's same-size overwrite, may touch
  a file's original bytes, and a kid3 write is not always in place. See `go doc ./internal/mp4tags`.
- **Offline libraries**: a missing base path makes a library *offline*: a scan is skipped, records are
  always kept, and its config stays editable.
- **Server** (`internal/server`): stdlib mux (Go 1.22 patterns), API reuses `search.Run()`. File ids are
  opaque 24-hex strings (`db.NewID`). Streaming is `http.ServeContent` (Range = instant seek).
  Thumbnails/views are on-demand libheif/ffmpeg, cached in the data dir (`--data-dir`/
  `$TIDECOMB_DATA_DIR`) keyed by kind+id+mtime+t. **The HTTP API contract is
  `docs/developer/openapi.yaml`** (hand-maintained OpenAPI 3.1, since the mux is unannotated): update it
  whenever you add or change an endpoint, query param, or response shape; the native clients are built
  against it.
- **Logging is `internal/telemetry`, not stdlib `log`.** One call site yields a log line, a
  `library_events` row and a metric; the vocabulary is failures only, and the event sink must stay off
  the request path.
- **Metrics are `internal/metrics`, the only package allowed to import `prometheus/client_golang`.**
  `library` is the deepest label (never a file id, path, username or search term), and `/metrics` is on
  only when `--metrics-token` is set.
- **Scheduler** (`internal/schedule` + `internal/server/scheduler.go`): `internal/schedule` is a pure
  due-time function, jobs run inline and sequentially, and a scheduled scan is an ordinary scan through
  the same `(*Server).run`.
- **Discovery** (`internal/discovery`): the published host record is `<host>-tidecomb.local`, never
  `<host>.local`, and the macOS app advertises through Bonjour instead, so it starts its child with
  `--announce=false`. See `TC-0197` (Server discovery).

## Where the detail lives

Subsystem invariants are not in this file. Path-scoped rules in `.claude/rules/` load when you **read** a
file they govern (a Grep or Glob hit does not), so when planning, before any file is open, read the
topic's file from this table first.

| Topic | Read (`*.md` rows are in `.claude/rules/`) |
|---|---|
| Anything under `web/` | `frontend.md` |
| Subtitle editing, waveform | `subtitle-editing.md` |
| Hover-preview slideshow | `hover-preview.md` |
| Thumbnail picker | `thumbnail-picker.md` |
| Video cutter, smart cut | `video-cutter.md` |
| Audio cutter | `audio-cutter.md` |
| Job Queue | `job-queue.md` |
| Encode quality check | `quality-check.md` |
| Server identity, auth, library management, folder browsing | `server-auth.md` |
| Scans, diagnostics, media integrity, Repair file | `scan-jobs.md` |
| Delete, trash | `delete-and-trash.md` |
| Move, organize | `file-move.md` |
| Audio artwork: showing it, and the set-artwork API | `audio-artwork.md` |
| Online artwork lookup: catalogs, what is sent, the switch, Album art results | `artwork-lookup.md` |
| Photo convert | `photo-convert.md` |
| Download selected files (ZIP) | `file-download.md` |
| Lossless rotation | `rotation.md` |
| Refresh, validate, restore metadata | `file-refresh.md` |
| Ingest, uploads, device tokens | `ingest.md` |
| Audio loudness: measuring it, when it is kept or dropped | `scan-jobs.md` (Loudness), `go doc ./internal/loudness` |
| Go packages `mp4tags`, `telemetry`, `metrics`, `dateset`, `schedule`, `discovery`, `db` | the package's `doc.go` (`go doc ./internal/<pkg>`); `go-package-docs.md` |
| Scan pipeline, change and move detection, ratings, offline libraries | `TC-0192` (Architecture and design decisions) |
| Schema, FTS5, access layer, versioning | `TC-0193` (Database design) |
| Keywords | `TC-0195` (Keywords and keyword search) |
| The ffmpeg we ship: version, source, features | `packaging/ffmpeg/ffmpeg.conf`, read by the image and Windows builds |
| Metrics, daily rollup | `docs/user/metrics.md` |
| HTTP API | `docs/developer/openapi.yaml` |
| Building | `CONTRIBUTING.md` |
| Discovery, releasing | `TC-0197` (Server discovery), `TC-0199` (Cutting a release) |

## Where new notes go

A new feature's invariants go in a rule file (or a package's `doc.go`), never here: set its `paths:`
globs, `ls` each (a glob matching nothing fails silently), and add one row above. Cross-cutting
rationale goes in `TC-0192` (Architecture and design decisions) or `TC-0193` (Database design). Rules and docs are
public: no library, file or title names.

## Conventions

- CLI output is kubectl-style: `-o tabular|json|yaml`; tabular result counts go to stderr so piped JSON
  stays clean. Keep new commands/flags mirroring this.
- Tests: pure logic is hermetic (synthetic MP4 atoms in `mp4tags_test.go`, canned exiftool JSON in
  `photometa_test.go`, `BuildWhere` string/args assertions). DB-touching tests use
  `internal/mtest.Store(t)`, a **throwaway temp-file SQLite store**: no external service, so
  `go test ./...` runs the whole suite anywhere. Don't depend on anyone's real libraries. Synthesize
  media instead: `ffmpeg -f lavfi -i sine=...` for m4a/mp4, `kid3-cli -c 'set rating 80'` for rating
  atoms, `exiftool -Rating=N` for photos.
- **Examples, tests and docs use generic names**: libraries `videos`, `photos`, `music`, `movies`; paths
  like `/path/to/media`; "the server" or "a Linux host" for a machine, **never a real hostname** (in commit
  messages and PR text too).
- **Never commit a filename, path or title from a real media library, or a library's name.** A library
  is named by its owner and the name says what they keep; the person running a server is usually not
  the person reading this repo. Identify a real file by its **record id** (the 24-hex id the dashboard
  uses; open it as `#/file/<id>`) plus the library **type** (video / photo / audio / mixed) and any
  structural facts that matter: codecs, container, duration, track count, size. That is enough to
  re-run a check and carries nothing about the content. This applies to code comments, tests, `docs/`,
  **commit messages and PR bodies**, and this file. A commit message cannot be corrected by editing it,
  only by rewriting history, so check it before committing. Resolve a path to its id with a read-only
  query against the index when you need one.
