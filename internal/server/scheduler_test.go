package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/schedule"
)

// testMaintenance builds a scheduler with a fixed clock. Tests drive pass
// directly and never start the ticker: a real timer would make every
// assertion here a race.
func testMaintenance(s *Server, now time.Time) *maintenance {
	m := newMaintenance(s, MaintenanceOptions{Hour: 3})
	m.now = func() time.Time { return now }
	return m
}

func jobRun(t *testing.T, s *Server, scope, job string) (db.JobRun, bool) {
	t.Helper()
	runs, err := s.store.JobRuns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r, ok := runs[db.JobRunKey(scope, job)]
	return r, ok
}

// A library that has never been maintained gets scanned, and the run is
// recorded so it does not immediately run again.
func TestMaintenanceRunsAndRecords(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	now := time.Now()
	m := testMaintenance(s, now)

	m.pass(now)

	run, ok := jobRun(t, s, "clips", db.JobScan)
	if !ok {
		t.Fatal("the scan job recorded no run")
	}
	if run.LastErr != "" {
		t.Errorf("scan failed: %q", run.LastErr)
	}
	if run.LastOK.IsZero() {
		t.Error("a successful run should set last_ok")
	}
	// The scan went through the ordinary path, so it is visible in the
	// same status endpoint a manual scan reports through.
	if job, ok := s.scans.status("clips"); !ok || job.Mode != "pending" {
		t.Errorf("scheduled scan not visible in scan status: %+v", job)
	}
	// The global jobs ran too.
	for _, job := range []string{db.JobSessionSweep, db.JobThumbEvict} {
		if _, ok := jobRun(t, s, db.GlobalScope, job); !ok {
			t.Errorf("global job %s did not run", job)
		}
	}
}

// The scheduler is not a job queue. Once a job has run, a second pass at
// the same instant must do nothing.
func TestMaintenanceSecondPassIsQuiet(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	now := time.Now()
	m := testMaintenance(s, now)

	m.pass(now)
	first, _ := jobRun(t, s, "clips", db.JobScan)

	// A minute later nothing is due: the next weekly slot is days away.
	later := now.Add(time.Minute)
	m.now = func() time.Time { return later }
	m.pass(later)

	second, _ := jobRun(t, s, "clips", db.JobScan)
	if !second.LastRun.Equal(first.LastRun) {
		t.Errorf("job ran again: %s then %s", first.LastRun, second.LastRun)
	}
}

// A three-day outage owes one scan, not three.
func TestMaintenanceMissedRunFiresOnce(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	lib.ScanSchedule = schedule.Daily
	if err := s.store.SaveLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}

	start := time.Now().Add(-72 * time.Hour)
	if err := s.store.RecordJobRun(ctx, db.JobRun{
		Scope: "clips", Job: db.JobScan, LastRun: start, LastOK: start,
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	m := testMaintenance(s, now)
	m.pass(now)

	run, _ := jobRun(t, s, "clips", db.JobScan)
	// Stored as unix seconds, so compare at that resolution.
	if !run.LastRun.Equal(now.Truncate(time.Second)) {
		t.Fatalf("overdue job did not run: last_run %s, want %s", run.LastRun, now)
	}
	// Having caught up, it is scheduled one interval on — the two missed
	// days are not owed.
	next := schedule.Next(run.LastRun, schedule.Daily, m.hour)
	if !next.After(now) {
		t.Errorf("next run %s is not in the future", next)
	}
	soon := now.Add(time.Minute)
	m.now = func() time.Time { return soon }
	m.pass(soon)
	if again, _ := jobRun(t, s, "clips", db.JobScan); !again.LastRun.Equal(run.LastRun) {
		t.Error("the caught-up job ran a second time")
	}
}

// An offline library is skipped *without recording a run*, so it scans as
// soon as the drive comes back rather than waiting out an interval. A
// removable drive is unplugged most of the time, so this must also be
// silent — no event per miss.
func TestMaintenanceSkipsOfflineLibrary(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	lib.Path = filepath.Join(t.TempDir(), "unplugged")
	if err := s.store.SaveLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	m := testMaintenance(s, now)
	m.pass(now)

	if _, ok := jobRun(t, s, "clips", db.JobScan); ok {
		t.Error("an offline library recorded a scan run; it must stay due")
	}
	if _, ok := jobRun(t, s, "clips", db.JobTempSweep); ok {
		t.Error("an offline library recorded a temp sweep; the trash is unreachable")
	}
	events, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Errorf("a skipped offline scan should be silent, got %+v", events)
	}
	// The server-owned jobs are unaffected by a library being offline.
	if _, ok := jobRun(t, s, db.GlobalScope, db.JobSessionSweep); !ok {
		t.Error("an offline library blocked the global jobs")
	}
}

// A manual scan already in flight wins; the scheduled one is skipped
// without recording, so it retries on the next tick.
func TestMaintenanceSkipsLibraryAlreadyScanning(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	if _, ok := s.scans.begin("clips", 0, jobActor{}); !ok {
		t.Fatal("could not claim the scan slot")
	}
	defer s.scans.finish("clips", &scanResult{}, nil)

	now := time.Now()
	m := testMaintenance(s, now)
	m.pass(now)

	if _, ok := jobRun(t, s, "clips", db.JobScan); ok {
		t.Error("recorded a run for a library that was already scanning")
	}
}

// "off" means off: no scan, ever, and no recorded run either.
func TestMaintenanceRespectsOffSchedule(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	lib.ScanSchedule = schedule.Off
	lib.LogSchedule = schedule.Off
	if err := s.store.SaveLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	m := testMaintenance(s, now)
	m.pass(now)

	for _, job := range []string{db.JobScan, db.JobLogPrune, db.JobTempSweep} {
		if _, ok := jobRun(t, s, "clips", job); ok {
			t.Errorf("job %s ran for a library with scheduling off", job)
		}
	}
}

// The scan job seeds from the library's existing last_scan, so upgrading
// an installation does not rescan every library the moment it restarts.
func TestMaintenanceSeedsFromLastScan(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	// Scanned an hour ago, with no job_runs row — exactly the state an
	// upgraded database is in.
	recent := time.Now().Add(-time.Hour).Unix()
	if err := s.store.UpdateLibraryStats(ctx, db.Library{
		ID: "clips", FileCount: 2, TotalSize: 100, LastScan: &recent,
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	m := testMaintenance(s, now)
	m.pass(now)

	if _, ok := jobRun(t, s, "clips", db.JobScan); ok {
		t.Error("a library scanned an hour ago was rescanned on the first pass")
	}
}

// Log cleanup applies the library's configured caps, and records its run
// only in job_runs. It must not write a library event: that would count
// against the very cap it just enforced, leaving the table permanently one
// row over and pruning forever.
func TestMaintenanceLogPrune(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	lib.ScanSchedule = schedule.Off // isolate the prune from a scan
	lib.LogMaxEntries = 2
	if err := s.store.SaveLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	var batch []db.LibraryEvent
	for i := range 6 {
		batch = append(batch, db.LibraryEvent{
			Library: "clips", TS: now.Add(-time.Duration(i) * time.Minute).Unix(),
			Level: db.LevelError, Event: db.EventExtractFailed, Path: "x.mp4",
		})
	}
	if err := s.store.AppendEvents(ctx, batch); err != nil {
		t.Fatal(err)
	}

	m := testMaintenance(s, now)
	m.pass(now)

	events, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("kept %d events, want the configured cap of 2: %+v", len(events), events)
	}
	if _, ok := jobRun(t, s, "clips", db.JobLogPrune); !ok {
		t.Error("the prune recorded no run")
	}

	// The pass converges: a second prune a week later finds the table
	// already at its cap and changes nothing. If the job wrote an event
	// about its own work this would fail, because that row would itself
	// have pushed the library over the cap.
	later := now.AddDate(0, 0, 8)
	m.now = func() time.Time { return later }
	m.pass(later)
	after, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(events) {
		t.Errorf("a second prune changed the table: %d then %d events: %+v", len(events), len(after), after)
	}
}

// The temp sweep removes abandoned remux temps and records what it freed.
func TestMaintenanceTempSweep(t *testing.T) {
	s, _, media, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	lib.ScanSchedule = schedule.Weekly
	if err := s.store.SaveLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}

	orphan := filepath.Join(filepath.Dir(media), ".convert-abandoned.mp4")
	if err := os.WriteFile(orphan, []byte("debris"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	m := testMaintenance(s, now)
	m.pass(now)

	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Error("the abandoned temp was not swept")
	}
	events, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var swept bool
	for _, e := range events {
		if e.Event == db.EventTempSwept {
			swept = true
		}
	}
	if !swept {
		t.Errorf("the sweep left no record of its work: %+v", events)
	}
}

// A library with diagnostics off has no history to bound, and the prune
// must not resurrect one by recording that it ran.
func TestMaintenanceLogPruneSkipsOptedOutLibrary(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	lib.Diagnostics = config.DiagnosticsOff
	lib.ScanSchedule = schedule.Off
	if err := s.store.SaveLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	m := testMaintenance(s, now)
	m.pass(now)

	events, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Errorf("an opted-out library gained events: %+v", events)
	}
}

// "off" means the library keeps no history at all, and the scheduler is a
// writer like any other: a sweep that removes something must stay silent
// on an opted-out library. Distinct from the log_prune case below because
// here the job runs and does real work — it just must not record it.
func TestMaintenanceTempSweepRespectsDiagnosticsOptOut(t *testing.T) {
	s, _, media, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	lib.Diagnostics = config.DiagnosticsOff
	if err := s.store.SaveLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}

	orphan := filepath.Join(filepath.Dir(media), ".convert-abandoned.mp4")
	if err := os.WriteFile(orphan, []byte("debris"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	m := testMaintenance(s, now)
	m.pass(now)

	// The work still happens — the opt-out is about retention, not about
	// leaving debris on the user's disk.
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Error("the sweep should still remove debris on an opted-out library")
	}
	events, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Event == db.EventTempSwept {
			t.Errorf("recorded an event for a library with diagnostics off: %+v", e)
		}
	}
}

// Shutting down mid-pass stops the scheduler rather than working through
// the rest of the list against a store that is about to close.
func TestMaintenanceStopsOnShutdown(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	now := time.Now()
	m := testMaintenance(s, now)

	s.cancel()
	m.pass(now)

	if _, ok := jobRun(t, s, db.GlobalScope, db.JobSessionSweep); ok {
		t.Error("the scheduler ran work after the server context was cancelled")
	}
}

// The planner's statistics are refreshed by a registered global job (TC-0142):
// the library-scoped date-sort index is only safe beside idx_files_no_gps while
// they exist, and they go stale as a library grows.
func TestAnalyzeJobIsRegisteredAndRuns(t *testing.T) {
	srv, _, _, _ := newTestServer(t)
	m := testMaintenance(srv, time.Now())
	found := false
	for _, j := range m.globalJobs() {
		found = found || j.name == db.JobAnalyze
	}
	if !found {
		t.Fatal("analyze is not registered as a global job")
	}
	if err := m.runAnalyze(context.Background()); err != nil {
		t.Fatal(err)
	}
}
