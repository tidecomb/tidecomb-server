package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
)

func TestJobRunRoundTrip(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()

	runs, err := s.JobRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("a fresh store should record no runs, got %d", len(runs))
	}

	started := time.Unix(1700000000, 0)
	if err := s.RecordJobRun(ctx, JobRun{
		Scope: "music", Job: JobScan, LastRun: started, LastOK: started,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordJobRun(ctx, JobRun{
		Scope: GlobalScope, Job: JobSessionSweep, LastRun: started, LastOK: started,
	}); err != nil {
		t.Fatal(err)
	}

	runs, err = s.JobRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("got %d runs, want 2: %+v", len(runs), runs)
	}
	got := runs[JobRunKey("music", JobScan)]
	if !got.LastRun.Equal(started) {
		t.Errorf("LastRun = %s, want %s", got.LastRun, started)
	}
	if got.LastErr != "" {
		t.Errorf("LastErr = %q, want empty", got.LastErr)
	}
	// A library-scoped and a global job with the same timestamp must not
	// collide in the key space.
	if _, ok := runs[JobRunKey(GlobalScope, JobSessionSweep)]; !ok {
		t.Error("the global job run is missing")
	}
}

// A failed run advances last_run (so the job reschedules normally instead
// of retrying in a tight loop) but must not clobber the last genuine
// success — "when did this last actually work" is the question a user asks
// after a run of failures.
func TestJobRunFailurePreservesLastOK(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()

	ok := time.Unix(1700000000, 0)
	if err := s.RecordJobRun(ctx, JobRun{Scope: "music", Job: JobScan, LastRun: ok, LastOK: ok}); err != nil {
		t.Fatal(err)
	}
	failed := ok.Add(24 * time.Hour)
	if err := s.RecordJobRun(ctx, JobRun{
		Scope: "music", Job: JobScan, LastRun: failed, LastErr: "library path is not mounted",
	}); err != nil {
		t.Fatal(err)
	}

	runs, err := s.JobRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := runs[JobRunKey("music", JobScan)]
	if !got.LastRun.Equal(failed) {
		t.Errorf("LastRun = %s, want the failed attempt at %s", got.LastRun, failed)
	}
	if !got.LastOK.Equal(ok) {
		t.Errorf("LastOK = %s, want the earlier success at %s", got.LastOK, ok)
	}
	if got.LastErr == "" {
		t.Error("LastErr should record why the last attempt failed")
	}
}

// Never-run must read back as the zero time, not as 1970: the scheduler
// treats a zero time as "due now" and a 1970 timestamp would be a real
// (and enormously overdue) date, which happens to behave the same here but
// would silently break any future "last ran N ago" display.
func TestJobRunNeverRunIsZeroTime(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	if err := s.RecordJobRun(ctx, JobRun{Scope: "music", Job: JobTempSweep}); err != nil {
		t.Fatal(err)
	}
	runs, err := s.JobRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := runs[JobRunKey("music", JobTempSweep)]
	if !got.LastRun.IsZero() || !got.LastOK.IsZero() {
		t.Errorf("zero times should round-trip as zero, got run=%v ok=%v", got.LastRun, got.LastOK)
	}
}

// Deleting a library takes its scheduler state with it. There is no FK, so
// leftover rows would be inherited by a library later created with the
// same id and read as "already scanned recently".
func TestDeleteLibraryPurgesJobRuns(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()

	lib := &config.Library{ID: "music", Name: "Music", Path: "/m", Type: config.MediaTypeAudio}
	if err := s.CreateLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	for _, job := range []string{JobScan, JobLogPrune, JobTempSweep} {
		if err := s.RecordJobRun(ctx, JobRun{Scope: "music", Job: job, LastRun: now, LastOK: now}); err != nil {
			t.Fatal(err)
		}
	}
	// A global job must survive: it belongs to no library.
	if err := s.RecordJobRun(ctx, JobRun{Scope: GlobalScope, Job: JobThumbEvict, LastRun: now, LastOK: now}); err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteLibrary(ctx, "music"); err != nil {
		t.Fatal(err)
	}
	runs, err := s.JobRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("got %d runs after deleting the library, want only the global one: %+v", len(runs), runs)
	}
	if _, ok := runs[JobRunKey(GlobalScope, JobThumbEvict)]; !ok {
		t.Error("deleting a library must not take global job state with it")
	}
}

// The schedule columns reach an existing database through the same guarded
// ALTER that carried diagnostics — libraries is control-plane state that a
// version bump never rebuilds.
func TestLibraryScheduleColumnMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "presched.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.DB().ExecContext(ctx, `
		DROP TABLE libraries;
		CREATE TABLE libraries (
		  id TEXT PRIMARY KEY, name TEXT NOT NULL,
		  path TEXT NOT NULL DEFAULT '', type TEXT NOT NULL DEFAULT '',
		  structure TEXT NOT NULL DEFAULT '', columns TEXT NOT NULL DEFAULT '',
		  default_view TEXT NOT NULL DEFAULT '', convert_quality TEXT NOT NULL DEFAULT '',
		  diagnostics TEXT NOT NULL DEFAULT '',
		  file_count INTEGER NOT NULL DEFAULT 0, total_size INTEGER NOT NULL DEFAULT 0,
		  last_scan INTEGER);
		INSERT INTO libraries(id, name, path, type) VALUES('music','Music','/m','audio');`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	got, err := s2.GetLibrary(ctx, "music")
	if err != nil {
		t.Fatalf("row should survive the column migration: %v", err)
	}
	// Empty/zero means "use the default", so an upgraded library becomes
	// self-maintaining without anyone opting in.
	if got.ScanSchedule != "" || got.LogSchedule != "" || got.LogMaxAge != 0 || got.LogMaxEntries != 0 {
		t.Errorf("upgraded row should carry empty schedule config, got %+v", got)
	}
	if got.ScanFrequency() != "weekly" || got.LogFrequency() != "weekly" {
		t.Errorf("upgraded row should default to weekly, got scan=%q log=%q",
			got.ScanFrequency(), got.LogFrequency())
	}
	if got.LogRetentionEntries() != config.DefaultLogMaxEntries {
		t.Errorf("LogRetentionEntries = %d, want the default %d",
			got.LogRetentionEntries(), config.DefaultLogMaxEntries)
	}

	got.ScanSchedule, got.LogSchedule = "daily", "monthly"
	got.LogMaxAge, got.LogMaxEntries = 30, 250
	if err := s2.SaveLibrary(ctx, got); err != nil {
		t.Fatalf("SaveLibrary after migration: %v", err)
	}
	got, err = s2.GetLibrary(ctx, "music")
	if err != nil {
		t.Fatal(err)
	}
	if got.ScanSchedule != "daily" || got.LogSchedule != "monthly" ||
		got.LogMaxAge != 30 || got.LogMaxEntries != 250 {
		t.Fatalf("schedule config not persisted: %+v", got)
	}
	if got.LogRetentionAge() != 30*24*time.Hour {
		t.Errorf("LogRetentionAge = %s, want 720h", got.LogRetentionAge())
	}
}
