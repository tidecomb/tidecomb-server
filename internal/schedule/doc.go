// Package schedule decides when a recurring maintenance job is next due.
//
// It is deliberately a pure function of (last run, now, frequency, hour)
// with no database, filesystem or clock of its own — the same shape as
// search.BuildWhere, and testable without any of them.
//
// Frequencies are a small enum rather than cron expressions. Cron buys
// arbitrary "3am on the first Tuesday" precision that nothing here needs,
// at the cost of a parser and a UI that has to explain cron to someone
// configuring a photo library. What is actually wanted is "roughly this
// often, and not in the middle of the afternoon" — which is an interval
// plus a preferred hour.
//
// Scheduler (`internal/schedule` + `internal/server/scheduler.go`,
// `TC-0019`): maintenance
// used to be attached to whatever unrelated event was nearby — sessions swept
// on database open, diagnostics pruned at the end of a scan, orphaned remux
// temps removed by nothing. `tidecomb serve` now runs an in-process scheduler.
// `internal/schedule` is a pure due-time function (`Due`/`Next` over
// `off|daily|weekly|monthly` plus a wall-clock hour) — no DB, no clock,
// unit-tested like `search.BuildWhere`; keep it that way.
//
// `maintenance.pass(now)` is the whole runner: it lists due jobs and runs them
// inline and sequentially on one goroutine (three libraries scanning at once
// on one disk reads as a fault), so a pass that overruns a tick just delays
// the next. Missed runs fire once, not once per missed interval — this is a
// scheduler, not a job queue. Five jobs: per-library `scan` (always
// `SelectPending`; `verify`/`all` re-read content and stay deliberate
// actions), `log_prune`, `temp_sweep` (`remux.SweepOrphans`), and server-wide
// `session_sweep` and `thumb_evict` (`internal/thumbcache`).
//
// Schedules are columns on `libraries` (`scan_schedule`, `log_schedule`,
// `log_max_age`, `log_max_entries`) following the empty-means-default
// convention, so they ride the existing PATCH/`ValidateLibrary` path; run
// state is the separate control-plane table `job_runs` (`(scope, job) →
// last_run/last_ok/last_error`, scope `”` = server-wide). A scheduled scan is
// an ordinary scan — same `scanner.begin` lock, same `library_events`, same
// status endpoint — because it calls the same synchronous `(*Server).run`;
// never fork a second path for it.
//
// A job that cannot run (offline library, scan already in flight) is skipped
// without recording a run, so it stays due instead of waiting out an interval,
// and silently, since a removable drive is unplugged most of the time.
// `log_prune` deliberately writes no `library_events` row: it trims that
// table, so reporting itself would count against the cap it just enforced.
// Gated on `canWrite`; `tidecomb serve --maintenance-hour` (default 3,
// `$TIDECOMB_MAINTENANCE_HOUR`) / `--no-maintenance`.
//
// `server.New` therefore returns an `io.Closer`, and scans run under a
// server-lifetime context — still not the request's (a disconnect must not
// kill a scan) but cancellable at shutdown, so a scan can no longer outlive
// the store.
package schedule
