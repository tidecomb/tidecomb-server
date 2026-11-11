// Package telemetry is the one place the server reports that something
// happened.
//
// It exists because the 2026-08-15 torn-write incident produced no usable
// record of itself: the message went to stderr, the macOS app captures stderr
// into an in-memory buffer it only reads to explain a crash, and the diagnosis
// ended up coming from hexdumping an MP4. See
// TC-0028.
//
// The design is one call site, three renderings. A Signal carries a stable
// event name, and that name is the join key across the tiers:
//
//   - a structured log line, always — this package, today;
//   - a library_events row, when the Signal names an event and the library has
//     not opted out — Phase 1, through a sink the server installs;
//   - a metric, chosen by a compile-time map from the event name — Phase 2+.
//
// Only the log tier is implemented. Signal is defined now so the call sites
// converted in this phase do not have to move again when the others land.
//
// # Destinations
//
// Output goes to stderr AND, unless disabled, a rotated file. Both, on every
// platform, deliberately: stderr is what `docker logs` and journald consume and
// what a Linux operator expects, while the file is what makes "where are the
// logs" answerable in the dashboard on macOS, in a container, and on whatever
// gets packaged later. At this volume the duplication costs nothing.
//
// Logging is `internal/telemetry`, not stdlib `log`
// (`TC-0028`). One
// call site, three renderings: a `Signal` carries a stable event name
// (`write_failed`, `write_torn`, `convert_failed`, `delete_failed`,
// `move_failed`, `job_failed`) which is the join key across a structured log
// line and a `library_events` row (both live) and a metric (Phase 2+) — so a
// call site names its event once and never moves again.
//
// The event tier goes through `Server.report` →
// `internal/server/eventsink.go`: a buffered, batching sink off the request
// path (100 rows or 2s per transaction, non-blocking `Record` that drops
// rather than stalls a handler, per-library `diagnostics` opt-out applied at
// flush). That shape is not optional — SQLite has one writer and
// `busy_timeout` does not rescue a transaction upgrading from read to write
// (see `photoconvert.reindexMu`), so an inline write would contend for the
// writer exactly when things are already failing.
//
// The vocabulary is failures only: adding a success event (a `file_played`,
// say) is what would turn steady-state write traffic from zero into a load.
// Server-wide events use the empty library scope like `job_runs`, and are
// trimmed by the same `log_prune` job registered a second time at
// `db.GlobalScope` — no new job name, no migration. An empty `Event` means
// log-only, which is the honest line between a developer detail and something
// a user can act on.
//
// Output goes to stderr and a rotated file on every platform: stderr is what
// `docker logs` and journald consume, the file is what makes "where are the
// logs" answerable in the dashboard (`GET /api/settings` reports the resolved
// path). `--log-file` (`$TIDECOMB_LOG_FILE`, empty = `<data-dir>/tidecomb.log`, `off` =
// stderr only) rotates on write at 10 MB × 5 — never on the maintenance
// scheduler, because a log can outgrow its cap between weekly ticks and a
// failing drive is exactly the burst that does it.
//
// `--log-level` (`$TIDECOMB_LOG_LEVEL`) sets the deployment's default and the
// `log_level` setting overrides it live via a `slog.LevelVar` — the one knob
// that is deliberately both flag and setting, because requiring a restart to
// raise the log level of the server you are diagnosing is precisely wrong;
// clearing the setting restores the flag's level. Low-level packages never
// reach a global sink: they take a callback (`scan.MetaOptions.OnFailure`,
// `photoconvert.Options.Warnf`) and the server translates at the boundary.
package telemetry
