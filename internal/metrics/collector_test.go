package metrics

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func fixedSource(snap Snapshot, calls *atomic.Int64) SnapshotFunc {
	return func(context.Context) (Snapshot, error) {
		if calls != nil {
			calls.Add(1)
		}
		return snap, nil
	}
}

var sampleSnapshot = Snapshot{
	Libraries: []LibrarySnapshot{
		{ID: "clips", Type: "video", Files: 533, Bytes: 1 << 40, Online: true,
			Writable: true, LastScan: 1786700000},
		// Offline, never scanned: the case the gauges exist for.
		{ID: "backup", Type: "mixed", Files: 12, Bytes: 4096, Online: false},
	},
	Jobs: []JobSnapshot{
		{Job: "scan", Scope: "clips", LastOK: 1786700000},
		{Job: "session_sweep", Scope: "", LastOK: 1786699000},
	},
}

// TestInventoryGauges covers the values an operator actually alerts on.
func TestInventoryGauges(t *testing.T) {
	r := testRegistry(t)
	r.SetSnapshotSource(fixedSource(sampleSnapshot, nil))
	out := scrape(t, r)

	for _, want := range []string{
		`tidecomb_library_files{library="clips"} 533`,
		`tidecomb_library_bytes{library="clips"} 1.099511627776e+12`,
		`tidecomb_library_online{library="clips"} 1`,
		`tidecomb_library_online{library="backup"} 0`,
		`tidecomb_library_writable{library="backup"} 0`,
		`tidecomb_library_info{library="backup",type="mixed"} 1`,
		`tidecomb_library_last_scan_timestamp_seconds{library="clips"} 1.7867e+09`,
		`tidecomb_job_last_success_timestamp_seconds{job="session_sweep",scope=""} 1.786699e+09`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s\n%s", want, filter(out, "tidecomb_library"))
		}
	}

	// A library that has never scanned must be ABSENT, not zero: a zero
	// timestamp reads as 1970, so "time since last scan" alerts would fire on
	// every library that has simply never run one.
	if strings.Contains(out, `tidecomb_library_last_scan_timestamp_seconds{library="backup"}`) {
		t.Error("a never-scanned library reported a last-scan timestamp")
	}
}

// TestSnapshotIsCached: two scrapes a second apart must not be two database
// reads, or a hand-set scrape interval multiplies load on the store.
func TestSnapshotIsCached(t *testing.T) {
	r := testRegistry(t)
	var calls atomic.Int64
	r.SetSnapshotSource(fixedSource(sampleSnapshot, &calls))

	scrape(t, r)
	scrape(t, r)
	scrape(t, r)
	if got := calls.Load(); got != 1 {
		t.Errorf("gathered %d times for three scrapes, want 1 within the TTL", got)
	}
}

// TestScrapeSurvivesAGatherError is the property that matters during an
// incident: the endpoint keeps serving what it has.
func TestScrapeSurvivesAGatherError(t *testing.T) {
	r := testRegistry(t)
	r.SetSnapshotSource(func(context.Context) (Snapshot, error) {
		return Snapshot{}, errors.New("database is locked")
	})

	out := scrape(t, r) // must not panic, must not 500
	if !strings.Contains(out, "tidecomb_build_info") {
		t.Error("a failed gather took the rest of the scrape with it")
	}
	if strings.Contains(out, "tidecomb_library_files") {
		t.Error("library gauges were emitted despite the gather failing")
	}

	// The count is asserted on a LATER scrape, and loosely.
	//
	// A counter incremented *during* a gather may or may not appear in that
	// same gather: client_golang collects concurrently, so whether
	// tidecomb_scrape_errors_total is read before or after the collector that
	// increments it is not deterministic. Asserting an exact value here made
	// this test fail two runs in three. The property that matters is that the
	// failure is counted at all.
	scrape(t, r)
	errs := countErrors(t, scrape(t, r))
	if errs < 1 {
		t.Errorf("failed gathers were not counted, got %v", errs)
	}
}

// TestScanAndJobCounters covers the bounded label sets and the two deliberate
// omissions: a not_mounted scan and a skipped job observe no duration.
func TestScanAndJobCounters(t *testing.T) {
	r := testRegistry(t)
	r.ScanFinished("clips", "pending", "ok", 42)
	r.ScanFinished("clips", "sideways", "sideways", 1) // both unknown
	r.ScanFinished("backup", "pending", "not_mounted", 0)
	r.ScanFiles("clips", "purged", 500)
	r.ScanFiles("clips", "invented", 3)
	r.ScanFiles("clips", "added", 0) // zero must record nothing
	r.ScanExtractFailures("clips", 4)
	r.JobFinished("log_prune", "ok", 0.5)
	r.JobFinished("scan", "skipped", 0)
	r.JobFinished("nonesuch", "weird", 1)

	out := scrape(t, r)
	for _, want := range []string{
		`tidecomb_scan_runs_total{library="clips",mode="pending",result="ok"} 1`,
		`tidecomb_scan_runs_total{library="clips",mode="other",result="other"} 1`,
		`tidecomb_scan_files_total{library="clips",outcome="purged"} 500`,
		`tidecomb_scan_files_total{library="clips",outcome="other"} 3`,
		`tidecomb_scan_extract_failures_total{library="clips"} 4`,
		`tidecomb_job_runs_total{job="log_prune",result="ok"} 1`,
		`tidecomb_job_runs_total{job="scan",result="skipped"} 1`,
		`tidecomb_job_runs_total{job="other",result="other"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s\n%s", want, filter(out, "tidecomb_scan_")+filter(out, "tidecomb_job_runs"))
		}
	}
	if strings.Contains(out, `outcome="added"`) {
		t.Error("a zero count should record nothing at all")
	}
	// not_mounted and skipped are outcomes, not durations.
	if !strings.Contains(out, `tidecomb_scan_duration_seconds_count{library="clips"} 2`) {
		t.Errorf("scan durations wrong:\n%s", filter(out, "duration_seconds_count"))
	}
	if strings.Contains(out, `tidecomb_scan_duration_seconds_count{library="backup"}`) {
		t.Error("an offline library observed a scan duration it never spent")
	}
	if !strings.Contains(out, `tidecomb_job_duration_seconds_count{job="log_prune"} 1`) {
		t.Errorf("job duration missing:\n%s", filter(out, "tidecomb_job_duration"))
	}
	if strings.Contains(out, `tidecomb_job_duration_seconds_count{job="scan"}`) {
		t.Error("a skipped job observed a duration")
	}
}

// TestForgetLibraryInvalidatesTheSnapshot: without this the gauges keep
// reporting a deleted library until the TTL expires, and a dashboard that
// lists something the user just deleted is a dashboard they stop trusting.
func TestForgetLibraryInvalidatesTheSnapshot(t *testing.T) {
	r := testRegistry(t)
	live := sampleSnapshot
	var calls atomic.Int64
	r.SetSnapshotSource(func(context.Context) (Snapshot, error) {
		calls.Add(1)
		return live, nil
	})

	if out := scrape(t, r); !strings.Contains(out, `library="backup"`) {
		t.Fatal("fixture did not report")
	}
	// The library goes, and so does its row in whatever the source reads.
	live = Snapshot{Libraries: sampleSnapshot.Libraries[:1], Jobs: sampleSnapshot.Jobs}
	r.ForgetLibrary("backup")

	out := scrape(t, r)
	if strings.Contains(out, `library="backup"`) {
		t.Errorf("a deleted library survived in the cached snapshot:\n%s", filter(out, "tidecomb_library"))
	}
	if calls.Load() != 2 {
		t.Errorf("source called %d times, want a fresh read after ForgetLibrary", calls.Load())
	}
}

// countErrors reads tidecomb_scrape_errors_total out of an exposition body.
func countErrors(t *testing.T, out string) float64 {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "tidecomb_scrape_errors_total ") {
			continue
		}
		v, err := strconv.ParseFloat(strings.Fields(line)[1], 64)
		if err != nil {
			t.Fatalf("parsing %q: %v", line, err)
		}
		return v
	}
	t.Fatalf("tidecomb_scrape_errors_total absent from:\n%s", out)
	return 0
}
