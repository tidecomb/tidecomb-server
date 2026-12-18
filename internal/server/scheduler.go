// The background maintenance scheduler.
//
// Before this, every recurring job in the product was attached to whatever
// unrelated event happened to be nearby: expired sessions were swept when
// the database was *opened*, so a server up for a month never swept again;
// diagnostics were pruned at the end of a *scan*, so a library nobody
// scanned kept its events forever; orphaned remux temps were removed by
// nothing at all. Those placements were never about when the work should
// happen — only about what code path existed. This replaces "what event is
// nearby" with "when should this run".
//
// Two properties are load-bearing:
//
//   - It is a scheduler, not a job queue. A missed window fires once. A
//     server that was down for two days owes one scan, not sixteen.
//   - Jobs run strictly sequentially, on this one goroutine. Maintenance
//     is background work on a machine someone is also using, and three
//     libraries scanning at once on one spinning disk is indistinguishable
//     from a fault.
//
// A scheduled scan is an *ordinary* scan: it takes the same per-library
// lock, writes the same library_events, and reports through the same
// status endpoint. There is deliberately no separate code path for it.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/schedule"
	"github.com/tidecomb/tidecomb-server/internal/staging"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
	"github.com/tidecomb/tidecomb-server/internal/thumbcache"
)

// MaintenanceOptions configures the scheduler.
type MaintenanceOptions struct {
	// Hour is the local wall-clock hour maintenance prefers (0-23).
	Hour int
	// Tick is how often due jobs are looked for. It bounds how late a job
	// starts, not how often it runs.
	Tick time.Duration
	// Disabled turns the scheduler off entirely, for a deployment that
	// drives maintenance from outside the process.
	Disabled bool
}

const (
	// DefaultMaintenanceHour is the small hour maintenance aims for.
	// Anything touching a media volume competes with whoever is using it.
	DefaultMaintenanceHour = 3
	// defaultTick is the sweep interval. Coarse on purpose: the finest
	// schedule is daily, so a job starting up to five minutes late is
	// immaterial, and a frequent tick would query the database all day to
	// learn there is nothing to do.
	defaultTick = 5 * time.Minute
	// sessionSweepFreq and thumbEvictFreq are the server-owned jobs'
	// schedules. They are not per-library configuration because they are
	// not per-library: they belong to state the server owns outright.
	sessionSweepFreq = schedule.Daily
	thumbEvictFreq   = schedule.Weekly
	// Daily, matching the 24h upload session TTL: a sweep much rarer than the TTL
	// leaves abandoned bytes sitting inside a user's library, which is
	// exactly the unmanaged growth the trash plan warns about.
	uploadSweepFreq = schedule.Daily
)

// maintenance runs due jobs on a timer, one at a time.
type maintenance struct {
	srv  *Server
	hour int
	tick time.Duration
	// now is injectable so tests can place the clock precisely instead of
	// sleeping.
	now      func() time.Time
	disabled bool

	stop chan struct{}
	done chan struct{}
}

func newMaintenance(s *Server, o MaintenanceOptions) *maintenance {
	m := &maintenance{
		srv:      s,
		hour:     o.Hour,
		tick:     o.Tick,
		now:      time.Now,
		disabled: o.Disabled,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	if m.hour < 0 || m.hour > 23 {
		m.hour = DefaultMaintenanceHour
	}
	if m.tick <= 0 {
		m.tick = defaultTick
	}
	return m
}

// startMaintenance launches the scheduler unless it is disabled.
func (s *Server) startMaintenance() {
	if s.maint == nil || s.maint.disabled {
		return
	}
	go s.maint.loop()
}

// loop sweeps for due jobs until stopped. Because pass runs jobs inline, a
// sweep that overruns a tick simply delays the next one — there is never
// more than one pass in flight, and never more than one job within it.
func (m *maintenance) loop() {
	defer close(m.done)
	t := time.NewTicker(m.tick)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-m.srv.ctx.Done():
			return
		case <-t.C:
			// Before the pass, so a flush happens on every tick regardless of
			// whether any job was due. Riding this ticker is what keeps the
			// rollup from needing a timer of its own.
			m.srv.flushRollup(m.srv.ctx, m.now())
			m.pass(m.now())
		}
	}
}

// Close stops the scheduler and waits for the job in flight to finish.
//
// The wait is bounded: a scan can run for many minutes and the process is
// shutting down, so after the grace period we stop waiting and let it be
// killed with the process. Server.Close has already cancelled the server
// context by then, which is what actually interrupts the scan.
func (m *maintenance) Close() error {
	if m.disabled {
		return nil
	}
	select {
	case <-m.stop:
		return nil // already stopping
	default:
		close(m.stop)
	}
	select {
	case <-m.done:
	case <-time.After(3 * time.Second):
	}
	return nil
}

// a job is one unit of due work.
type job struct {
	scope string // library id, or db.GlobalScope
	name  string
	freq  schedule.Freq
	// seed is the fallback "last run" for a job with no recorded run,
	// used to keep an upgrade from firing everything at once.
	seed time.Time
	run  func(ctx context.Context) error
}

// pass runs every job due at now, in order, one at a time. It is the whole
// scheduler; loop only decides when to call it.
func (m *maintenance) pass(now time.Time) {
	ctx := m.srv.ctx
	if err := ctx.Err(); err != nil {
		return
	}
	jobs, err := m.due(ctx, now)
	if err != nil {
		slog.Error("listing maintenance work", "err", err)
		return
	}
	for _, j := range jobs {
		if ctx.Err() != nil {
			return // shutting down; the rest stay due
		}
		started := m.now()
		err := j.run(ctx)
		// Counted before the skip check, because a skipped job records no run
		// — so this counter is the only thing that can explain why the job's
		// last_success is going stale on a library whose drive is unplugged.
		m.srv.metrics.JobFinished(j.name, jobResultLabel(err), m.now().Sub(started).Seconds())
		if errors.Is(err, errJobSkipped) {
			// Deliberately not recorded: the job did not run, so it stays
			// due and fires as soon as the obstacle (an unmounted drive, a
			// scan already in flight) is gone. Recording it would silently
			// push the next attempt out by a whole interval.
			continue
		}
		if err != nil {
			// j.scope is the library id, or "" for a server-wide job — the same
			// convention job_runs uses, carried into the Signal unchanged.
			m.srv.report(ctx, telemetry.Signal{
				Event: telemetry.EventJobFailed, Library: j.scope,
				Detail: j.name, Err: err,
			})
		}
		rec := db.JobRun{Scope: j.scope, Job: j.name, LastRun: started}
		if err == nil {
			rec.LastOK = started
		} else {
			rec.LastErr = db.TrimDetail(err.Error())
		}
		if err := m.srv.store.RecordJobRun(ctx, rec); err != nil {
			slog.Error("recording a maintenance run", "job", j.name, "scope", scopeLabel(j.scope), "err", err)
		}
	}
}

// due builds the list of jobs that should run at now.
func (m *maintenance) due(ctx context.Context, now time.Time) ([]job, error) {
	libs, err := m.srv.store.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}
	runs, err := m.srv.store.JobRuns(ctx)
	if err != nil {
		return nil, err
	}
	lastScans, err := m.lastScans(ctx)
	if err != nil {
		return nil, err
	}

	var candidates []job
	for _, lib := range libs {
		candidates = append(candidates, m.libraryJobs(lib, lastScans[lib.ID])...)
	}
	candidates = append(candidates, m.globalJobs()...)

	var out []job
	for _, j := range candidates {
		if schedule.Due(lastRun(runs, j.scope, j.name, j.seed), now, j.freq, m.hour) {
			out = append(out, j)
		}
	}
	return out, nil
}

// lastRun resolves when a job last ran: its recorded run if there is one,
// otherwise the caller's seed. One function because the dashboard's "next
// scan" hint has to answer the same question — a UI that disagrees with the
// scheduler about when a library is next due is worse than no hint.
func lastRun(runs map[string]db.JobRun, scope, job string, seed time.Time) time.Time {
	if r, ok := runs[db.JobRunKey(scope, job)]; ok {
		return r.LastRun
	}
	return seed
}

// nextScan reports when this library is next due a scheduled scan, or nil
// when there is no such moment: scheduling is off, or the library has never
// been scanned and so runs at the next tick rather than at a predictable
// time. Callers pass the job_runs map they already loaded.
func (m *maintenance) nextScan(lib config.Library, runs map[string]db.JobRun, lastScan *int64) *int64 {
	var seed time.Time
	if lastScan != nil && *lastScan > 0 {
		seed = time.Unix(*lastScan, 0)
	}
	next := schedule.Next(lastRun(runs, lib.ID, db.JobScan, seed), lib.ScanFrequency(), m.hour)
	if next.IsZero() {
		return nil
	}
	ts := next.Unix()
	return &ts
}

// lastScans maps library id to when it last scanned, used to seed the scan
// job on an installation that predates the scheduler.
func (m *maintenance) lastScans(ctx context.Context) (map[string]time.Time, error) {
	stats, err := m.srv.store.LibraryStats(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]time.Time, len(stats))
	for _, st := range stats {
		if st.LastScan != nil && *st.LastScan > 0 {
			out[st.ID] = time.Unix(*st.LastScan, 0)
		}
	}
	return out, nil
}

// libraryJobs are the per-library jobs, in the order they should run: the
// scan first (it is what a user is waiting on), then the cleanups that
// tidy up after it.
func (m *maintenance) libraryJobs(lib config.Library, lastScan time.Time) []job {
	return []job{
		{
			scope: lib.ID,
			name:  db.JobScan,
			freq:  lib.ScanFrequency(),
			// An upgraded installation has no recorded runs, and firing a
			// scan of every library the moment the server restarts is a
			// surprise. The library already knows when it last scanned, so
			// seed from that: a library scanned yesterday waits out its
			// interval like any other. The cleanup jobs below get no seed
			// — they are cheap, and nothing has ever bounded them, so
			// running once at startup is the point.
			seed: lastScan,
			run:  func(ctx context.Context) error { return m.runScan(ctx, lib) },
		},
		{
			scope: lib.ID,
			name:  db.JobLogPrune,
			freq:  lib.LogFrequency(),
			run:   func(ctx context.Context) error { return m.runLogPrune(ctx, lib) },
		},
		{
			scope: lib.ID,
			name:  db.JobTempSweep,
			// Tied to the scan schedule rather than configured separately:
			// the debris this removes is produced by operations on the
			// library, and one more knob per library buys nothing a user
			// would ever want to set differently. The consequence is
			// deliberate — setting scanning to "off" means "leave this
			// library alone", which includes not walking it looking for
			// temps.
			freq: lib.ScanFrequency(),
			run:  func(ctx context.Context) error { return m.runTempSweep(ctx, lib) },
		},
	}
}

// globalJobs are the jobs over state the server owns rather than a
// library's media. They are not configurable per library because they are
// not per library.
// globalLogPruneFreq matches the library default: server-wide events are rare
// by construction, so there is nothing to gain from trimming them more often.
const globalLogPruneFreq = schedule.Weekly

func (m *maintenance) globalJobs() []job {
	return []job{
		{
			scope: db.GlobalScope,
			name:  db.JobSessionSweep,
			freq:  sessionSweepFreq,
			run:   m.runSessionSweep,
		},
		{
			scope: db.GlobalScope,
			name:  db.JobThumbEvict,
			freq:  thumbEvictFreq,
			run:   m.runThumbEvict,
		},
		{
			// Abandoned uploads. Deliberately NOT folded into temp_sweep:
			// that one reclaims by file age, and a paused upload's staged
			// file is old by design — a client may legitimately resume days
			// later — so age is the one signal guaranteed to delete the
			// wrong thing here. Expiry on the session row is the only
			// honest clock.
			scope: db.GlobalScope,
			name:  db.JobUploadSweep,
			freq:  uploadSweepFreq,
			run:   m.runUploadSweep,
		},
		{
			// Finished-job history (jobhistory.go). Global because the
			// retention is one server-wide setting and the table is shared.
			scope: db.GlobalScope,
			name:  db.JobHistoryPrune,
			freq:  historyPruneFreq,
			run:   m.runHistoryPrune,
		},
		{
			// Artwork lookup results (artworkresults.go): expired rows,
			// rows past the 20,000-file cap and rows whose files are gone.
			// Local housekeeping only: it sends nothing to any catalog, so
			// "nothing runs on its own" (TC-0228) is not touched by it.
			scope: db.GlobalScope,
			name:  db.JobArtworkPrune,
			freq:  artworkPruneFreq,
			run:   m.runArtworkPrune,
		},
		{
			// Query-planner statistics (db.Store.Analyze). The library-scoped
			// date-sort index only stays out of the "needs location" filter's
			// way while the planner has them, and they go stale as a library
			// grows, so they are refreshed daily rather than once.
			scope: db.GlobalScope,
			name:  db.JobAnalyze,
			freq:  analyzeFreq,
			run:   m.runAnalyze,
		},
		{
			// The same log_prune job the libraries run, at the server-wide
			// scope — server-wide events (a scheduler failure has no library)
			// are stored with the empty library id, exactly as job_runs stores
			// a server-wide scope, and would otherwise be the one thing in
			// this table nothing ever trims. job_runs keys on (scope, job), so
			// this needs no new job name and no migration.
			scope: db.GlobalScope,
			name:  db.JobLogPrune,
			freq:  globalLogPruneFreq,
			run:   m.runGlobalLogPrune,
		},
	}
}

// runUploadSweep deletes expired upload sessions and their staged bytes.
//
// Bytes first, then the row — the same order deleteOne uses, and for the
// same reason: a row removed first strands the file, which nothing else
// knows how to find, and it would then sit inside the user's library
// forever. A staged file that cannot be removed (offline library) leaves
// the row in place so the next sweep tries again.
func (m *maintenance) runUploadSweep(ctx context.Context) error {
	expired, err := m.srv.store.ExpiredUploadSessions(ctx, time.Now().Unix())
	if err != nil {
		return err
	}
	var firstErr error
	for _, session := range expired {
		lib, err := m.srv.library(ctx, session.Library)
		if err != nil {
			// The library is gone; DeleteLibrary already purged its
			// sessions, so this is a stale row and dropping it is right.
			if delErr := m.srv.store.DeleteUploadSession(ctx, session.ID); delErr != nil && firstErr == nil {
				firstErr = delErr
			}
			continue
		}
		if err := staging.Remove(lib.Path, session.ID, session.Ext); err != nil {
			// Offline or unwritable: keep the row so the bytes are still
			// findable when the mount comes back.
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := m.srv.store.DeleteUploadSession(ctx, session.ID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// runGlobalLogPrune applies the default retention to server-wide events.
// There is no library row to configure them, and inventing a knob for a table
// that only fills up when maintenance is failing would be a setting nobody
// would ever open.
func (m *maintenance) runGlobalLogPrune(ctx context.Context) error {
	maxEntries, olderThan := globalEventRetention()
	if _, err := m.srv.store.ApplyEventRetention(ctx, db.GlobalScope, maxEntries, olderThan); err != nil {
		return err
	}
	// The daily rollup's retention rides the same job: both are "trim a table
	// nothing else trims", both are global, and a second job would be a second
	// thing to reason about for one DELETE.
	return m.srv.pruneRollup(ctx, m.now())
}

// errJobSkipped reports that a job could not run for an expected reason
// and must stay due rather than being recorded as having run.
var errJobSkipped = errors.New("skipped")

// runScan performs the scheduled scan of one library.
//
// The tier is always SelectPending — the cheap one that re-reads only
// files whose stat witness drifted. Verify re-hashes every file's content
// signature and All re-extracts everything; both are defensible as a
// deliberate action and neither is defensible unattended on a large
// library, so a schedule cannot select them.
func (m *maintenance) runScan(ctx context.Context, lib config.Library) error {
	// An offline library is skipped silently. scan.Scan would return
	// ErrNotMounted without walking or purging, so the safe behavior is
	// free — but a removable drive is unplugged most of the time, and an
	// event per miss would bury the library's real diagnostics under
	// noise. The library page reports when it last scanned; that is where
	// a long-unmounted drive becomes visible.
	if !mounted(lib.Path) {
		return errJobSkipped
	}
	// A conversion is rewriting this library's files. Scanning underneath
	// it would purge the record ids it is preserving (see convertjob.go),
	// so stay due and try again on the next tick.
	if m.srv.converts.runningFor(lib.ID) {
		return errJobSkipped
	}
	// A scan-all is working through the libraries one at a time. Joining
	// in would put two walks on the disk it is pacing; stay due and run
	// once it is done (scanalljob.go).
	if m.srv.scanAll.running() {
		return errJobSkipped
	}
	// A manual scan is already running. Skipping without recording means
	// this retries on the next tick rather than waiting out an interval.
	if _, started := m.srv.scans.begin(lib.ID, scan.SelectPending, scheduledActor); !started {
		return errJobSkipped
	}
	// Called inline, not with `go`: blocking here is what serializes the
	// scheduler. s.run owns the job registry entry from this point,
	// including marking it finished.
	err := m.srv.run(ctx, lib, scan.SelectPending)

	// The drive went away between the check above and the walk. That is
	// the offline case arriving a moment later than usual, so treat it the
	// same way: stay due rather than recording a failure and waiting out a
	// whole interval before trying the library again.
	if errors.Is(err, scan.ErrNotMounted) {
		return errJobSkipped
	}
	return err
}

// runLogPrune applies a library's diagnostics retention policy.
func (m *maintenance) runLogPrune(ctx context.Context, lib config.Library) error {
	// A library with diagnostics off has no history to bound: turning the
	// switch off already purged it, and nothing writes more.
	if !lib.RecordsDiagnostics() {
		return nil
	}
	var olderThan int64
	if age := lib.LogRetentionAge(); age > 0 {
		olderThan = m.now().Add(-age).Unix()
	}
	// Deliberately records no library event. Every other job reports what
	// it did into library_events, but this one *is* the thing that trims
	// library_events: an event written here counts against the very cap it
	// is reporting on, pushing the library back over it, so the next prune
	// removes that row and writes another — a self-sustaining trickle of
	// rows about nothing. Its run is recorded in job_runs like every other
	// job, and its visible effect is the bounded log itself.
	_, err := m.srv.store.ApplyEventRetention(ctx, lib.ID, lib.LogRetentionEntries(), olderThan)
	return err
}

// runTempSweep removes remux temps orphaned by a crash.
func (m *maintenance) runTempSweep(ctx context.Context, lib config.Library) error {
	if !mounted(lib.Path) {
		return errJobSkipped
	}
	res, err := remux.SweepOrphans(lib.Path, remux.MinOrphanAge)
	if err != nil {
		return err
	}
	// Piggyback the resting temp/staging byte counts on this pass: it
	// already walks the library on a schedule and already checked mounted()
	// above, which is exactly the cadence trash size rides on a scan for —
	// see UpdateTrashStats. A measurement failure is diagnostic-only and
	// must not turn a successful sweep into a failed job run.
	measured := m.now().Unix()
	if bytes, files, err := remux.Usage(lib.Path); err != nil {
		slog.Error("measuring resting temp files", "library", lib.ID, "err", err)
	} else if err := m.srv.store.UpdateTempStats(ctx, lib.ID, bytes, files, measured); err != nil {
		slog.Error("recording temp stats", "library", lib.ID, "err", err)
	}
	if bytes, files, err := staging.Usage(lib.Path); err != nil {
		slog.Error("measuring upload staging", "library", lib.ID, "err", err)
	} else if err := m.srv.store.UpdateStagingStats(ctx, lib.ID, bytes, files, measured); err != nil {
		slog.Error("recording staging stats", "library", lib.ID, "err", err)
	}
	// Scheduled work has to be discoverable after the fact through the
	// machinery that already exists — work that happens invisibly on a
	// timer is indistinguishable from a bug when it misbehaves. Only a
	// non-empty outcome is worth a row: a weekly "removed 0 files" per
	// library would crowd out the diagnostics the page is actually for.
	//
	// RecordsDiagnostics is checked here for the same reason every other
	// writer goes through newRecorder — "off" means the library keeps no
	// history at all, and a writer that does not know about the opt-out
	// silently defeats it.
	if res.Removed == 0 || !lib.RecordsDiagnostics() {
		return nil
	}
	err = m.srv.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: lib.ID,
		TS:      m.now().Unix(),
		Level:   db.LevelInfo,
		Event:   db.EventTempSwept,
		Detail: db.TrimDetail(fmt.Sprintf(
			"removed %d abandoned temporary file(s), freeing %d bytes", res.Removed, res.Bytes)),
	}})
	if err != nil {
		slog.Error("recording a temp sweep", "library", lib.ID, "err", err)
	}
	return nil
}

// runSessionSweep flushes the coalesced last-seen stamps, then deletes
// expired sessions and device tokens.
//
// Device tokens ride along with sessions rather than getting a job of
// their own for two reasons: they expire the same way (SQLite has no TTL
// index, so expiry is swept, not enforced), and "last seen" has to be
// written *somewhere* off the request path (see lastseen.go).
func (m *maintenance) runSessionSweep(ctx context.Context) error {
	// Flush before sweeping, so a credential used moments before it expired
	// still leaves its owner's last-seen time behind.
	if err := m.srv.flushSeen(ctx); err != nil {
		return err
	}
	if _, err := m.srv.store.SweepSessions(ctx); err != nil {
		return err
	}
	_, err := m.srv.store.SweepDeviceTokens(ctx, time.Now().Unix())
	return err
}

// runThumbEvict evicts stale, orphaned and cold thumbnail renders, then
// enforces the hover-preview cache's byte cap over whatever survived.
//
// The cap is also enforced continuously as frames are written
// (maybeEnforceHoverCap, hovercache.go); running it here too is what makes
// a server that never crosses the cap between hovers still converge, and
// what makes an operator's freshly-lowered cap take effect on a fixed
// schedule rather than only the next time someone happens to hover a video.
func (m *maintenance) runThumbEvict(ctx context.Context) error {
	if m.srv.thumbDir == "" {
		return nil
	}
	res, err := thumbcache.Prune(ctx, m.srv.store, m.srv.thumbDir, thumbcache.DefaultMaxAge, false)
	if err != nil {
		return err
	}
	// The prune itself succeeded; a failure recording its result is
	// diagnostic-only and must not turn a successful evict into a failed run.
	if err := m.srv.store.SetThumbCacheStats(ctx, res.KeptBytes, int64(res.Kept), m.now().Unix()); err != nil {
		slog.Error("recording thumbnail cache stats", "err", err)
	}
	max := m.srv.store.HoverCacheMaxBytes(ctx)
	_, _, keptBytes, keptFiles, err := thumbcache.EnforceHoverCap(m.srv.thumbDir, max)
	if err != nil {
		// The age-based prune above already succeeded; a cap-enforcement
		// failure is logged rather than failing the whole job over it.
		slog.Error("enforcing hover-preview cache cap", "err", err)
		return nil
	}
	m.srv.recordHoverCacheStats(ctx, keptBytes, keptFiles)
	return nil
}

// scopeLabel names a job's scope for a log line.
func scopeLabel(scope string) string {
	if scope == db.GlobalScope {
		return "server"
	}
	return scope
}

// analyzeFreq: daily, like the other housekeeping that runs at the maintenance
// hour. A library that doubles in a day is still planned on the right side of
// the choice the statistics exist for.
const analyzeFreq = sessionSweepFreq

// runAnalyze refreshes the planner's statistics.
func (m *maintenance) runAnalyze(ctx context.Context) error {
	return m.srv.store.Analyze(ctx)
}
