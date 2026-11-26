package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// The diagnostics endpoint is gated on library-admin rights, not mere read
// access: a viewer can do nothing about a file that failed to extract, and
// the rows carry tool error text about paths they may not otherwise browse.
func TestLibraryEventsAccess(t *testing.T) {
	s, h, _, _ := newTestServer(t)
	ctx := context.Background()
	if err := s.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: 1700000000, Level: db.LevelError,
		Event: db.EventExtractFailed, FileID: "abc", Path: "a.mp4",
		Detail: "ffprobe: Invalid data found when processing input",
	}}); err != nil {
		t.Fatal(err)
	}

	createUser(t, h, `{"username":"libadmin","password":"passphrase1","roles":{"clips":"admin"}}`)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)

	// The global admin (API token) sees the events.
	w := adminReq(t, h, "GET", "/api/libraries/clips/events", "")
	if w.Code != http.StatusOK {
		t.Fatalf("admin: %d %s", w.Code, w.Body)
	}
	var resp libraryEventsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Events) != 1 || resp.Events[0].Path != "a.mp4" {
		t.Fatalf("events = %+v", resp.Events)
	}
	if resp.Events[0].Detail == "" || resp.Events[0].FileID != "abc" {
		t.Errorf("event lost its detail/file id: %+v", resp.Events[0])
	}
	if resp.Counts["error"] != 1 {
		t.Errorf("counts = %v", resp.Counts)
	}

	// A per-library admin sees them too — scanning is their job.
	libadmin := login(t, h, "libadmin", "passphrase1")
	if w := jsonReq(t, h, "GET", "/api/libraries/clips/events", "", libadmin); w.Code != http.StatusOK {
		t.Errorf("library admin: %d %s", w.Code, w.Body)
	}

	// A viewer does not.
	viewer := login(t, h, "viewer1", "passphrase1")
	if w := jsonReq(t, h, "GET", "/api/libraries/clips/events", "", viewer); w.Code != http.StatusForbidden {
		t.Errorf("viewer: got %d, want 403", w.Code)
	}
	if w := jsonReq(t, h, "DELETE", "/api/libraries/clips/events", "", viewer); w.Code != http.StatusForbidden {
		t.Errorf("viewer clear: got %d, want 403", w.Code)
	}

	// Clearing empties the history.
	if w := adminReq(t, h, "DELETE", "/api/libraries/clips/events", ""); w.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", w.Code, w.Body)
	}
	w = adminReq(t, h, "GET", "/api/libraries/clips/events", "")
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Events) != 0 {
		t.Errorf("after clear: %+v", resp.Events)
	}
}

func TestLibraryEventsUnknownLibrary(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	if w := adminReq(t, h, "GET", "/api/libraries/nope/events", ""); w.Code != http.StatusNotFound {
		t.Errorf("got %d, want 404", w.Code)
	}
}

// A library with diagnostics off records nothing, and a scan of it also
// discards whatever earlier scans left — "off" means no history, not
// "no new history".
func TestRecorderRespectsOptOut(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: 1, Level: db.LevelError,
		Event: db.EventExtractFailed, Path: "old.mp4",
	}}); err != nil {
		t.Fatal(err)
	}

	lib.Diagnostics = "off"
	rec := s.newRecorder(ctx, *lib)
	rec.scanError(context.Canceled)
	rec.close()

	got, err := s.store.ListEvents(ctx, "clips", db.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("opted-out library kept events: %+v", got)
	}
}

// With recording on, a scan replaces the previous run's per-file failures
// (they describe the library as it is now) but keeps the scan history.
func TestRecorderReplacesFailuresKeepsHistory(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	// Stamped recently: closing the recorder applies the library's
	// retention policy, and history older than the age cap is supposed to
	// go (see TestRecorderAppliesRetention).
	recent := time.Now().Add(-time.Hour).Unix()
	if err := s.store.AppendEvents(ctx, []db.LibraryEvent{
		{Library: "clips", TS: recent, Level: db.LevelError, Event: db.EventExtractFailed, Path: "stale.mp4"},
		{Library: "clips", TS: recent, Level: db.LevelInfo, Event: db.EventScanDone, Detail: "earlier run"},
	}); err != nil {
		t.Fatal(err)
	}

	rec := s.newRecorder(ctx, *lib)
	rec.scanDone(0, &scanResult{Found: 2, MetaPending: 1, MetaFailed: 1})
	rec.close()

	got, err := s.store.ListEvents(ctx, "clips", db.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var failures, dones int
	for _, e := range got {
		switch e.Event {
		case db.EventExtractFailed:
			failures++
		case db.EventScanDone:
			dones++
		}
	}
	if failures != 0 {
		t.Errorf("stale per-file failures survived: %+v", got)
	}
	if dones != 2 {
		t.Errorf("scan history = %d entries, want the old one plus the new", dones)
	}
	// A run with failures is worth flagging, so it is not merely info.
	for _, e := range got {
		if e.Event == db.EventScanDone && e.Detail != "earlier run" && e.Level != db.LevelWarn {
			t.Errorf("scan with failures recorded at level %q", e.Level)
		}
	}
}

// Closing a scan's recorder applies the library's *configured* retention,
// not a fixed constant. A scan is what grows this table, so bounding it
// here keeps one badly broken library from sitting at many times its cap
// until the next scheduled prune — and using the same limits as the
// scheduler means the effective retention does not depend on which ran
// last.
func TestRecorderAppliesRetention(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	lib.LogMaxEntries = 3
	lib.LogMaxAge = 7 // days
	if err := s.store.SaveLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	lib, err = s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	var batch []db.LibraryEvent
	// Two runs older than the age cap, and four inside it.
	for i := range 2 {
		batch = append(batch, db.LibraryEvent{
			Library: "clips", TS: now.AddDate(0, 0, -30-i).Unix(),
			Level: db.LevelInfo, Event: db.EventScanDone, Detail: "ancient",
		})
	}
	for i := range 4 {
		batch = append(batch, db.LibraryEvent{
			Library: "clips", TS: now.Add(-time.Duration(i) * time.Hour).Unix(),
			Level: db.LevelInfo, Event: db.EventScanDone, Detail: "recent",
		})
	}
	if err := s.store.AppendEvents(ctx, batch); err != nil {
		t.Fatal(err)
	}

	rec := s.newRecorder(ctx, *lib)
	rec.close()

	got, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("kept %d events, want the configured cap of 3: %+v", len(got), got)
	}
	for _, e := range got {
		if e.Detail == "ancient" {
			t.Errorf("an event past the age cap survived: %+v", e)
		}
	}
}

// media_incomplete is the one per-file event that must NOT be cleared and
// rewritten on every scan. It describes a file's condition, and only a scan
// that actually re-checked that file has grounds to change what it says.
//
// The failure this guards against is silent and total: a --verify sweep
// finds damage across a whole library, the nightly pending scan runs, looks
// at three changed files, and — under the blanket clear extract_failed uses
// — wipes every finding. The user would see the diagnostics list empty
// itself overnight and conclude the problem went away.
func TestRecorderKeepsIncompleteFindingsItDidNotRecheck(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: time.Now().Unix(), Level: db.LevelError,
		Event: db.EventMediaIncomplete, FileID: "untouched", Path: "old.mp4",
		Detail: "found by an earlier sweep",
	}}); err != nil {
		t.Fatal(err)
	}

	// A scan that never looks at old.mp4.
	rec := s.newRecorder(ctx, *lib)
	rec.integrity(scan.Incomplete{ID: "other", Path: "other.mp4", Missing: 0})
	rec.close()

	got, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Event: db.EventMediaIncomplete})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Path != "old.mp4" {
		t.Fatalf("findings = %+v, want the untouched old.mp4 finding kept", got)
	}
}

// The other half: a file that has been restored must stop being accused.
// The evidence that justifies retracting is a check of that same file coming
// back whole, which is why the scan reports its verdict on healthy files too.
func TestRecorderRetractsFindingOnRepairedFile(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: time.Now().Unix(), Level: db.LevelError,
		Event: db.EventMediaIncomplete, FileID: "fixed", Path: "was-broken.mp4",
	}}); err != nil {
		t.Fatal(err)
	}

	rec := s.newRecorder(ctx, *lib)
	rec.integrity(scan.Incomplete{ID: "fixed", Path: "was-broken.mp4", Missing: 0})
	rec.close()

	got, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Event: db.EventMediaIncomplete})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("findings = %+v, want the repaired file's finding retracted", got)
	}
}

// A file that is still incomplete is re-reported exactly once: the delete
// and the insert are queued together, so the flush order (retract, then
// append) is what stops the fresh row being removed by its own retraction.
func TestRecorderReplacesFindingOnStillBrokenFile(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: time.Now().Unix(), Level: db.LevelError,
		Event: db.EventMediaIncomplete, FileID: "still", Path: "broken.mp4",
		Detail: "yesterday's finding",
	}}); err != nil {
		t.Fatal(err)
	}

	rec := s.newRecorder(ctx, *lib)
	rec.integrity(scan.Incomplete{ID: "still", Path: "broken.mp4", Missing: 4096})
	rec.close()

	got, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Event: db.EventMediaIncomplete})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("findings = %+v, want exactly one (not a duplicate, not none)", got)
	}
	if !strings.Contains(got[0].Detail, "4.0 KiB") {
		t.Errorf("detail = %q, want the current shortfall", got[0].Detail)
	}
}

// The same three-test shape as media_incomplete above, for
// backfill_failed: a file this pass never attempted keeps its old finding,
// a file that now succeeds has it retracted, and a file that fails again
// gets exactly one row rather than a duplicate.

func TestRecorderKeepsBackfillFailureItDidNotRecheck(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: time.Now().Unix(), Level: db.LevelWarn,
		Event: db.EventBackfillFailed, FileID: "untouched", Path: "old.mov",
		Detail: "found by an earlier scan",
	}}); err != nil {
		t.Fatal(err)
	}

	// A scan that attempts backfill on a different file only.
	rec := s.newRecorder(ctx, *lib)
	rec.backfillFailure(scan.BackfillOutcome{ID: "other", Path: "other.mov", Reason: "some other failure"})
	rec.close()

	got, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Event: db.EventBackfillFailed})
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, e := range got {
		paths[e.Path] = true
	}
	if !paths["old.mov"] {
		t.Fatalf("findings = %+v, want the untouched old.mov finding kept", got)
	}
}

func TestRecorderRetractsBackfillFailureOnFixedFile(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: time.Now().Unix(), Level: db.LevelWarn,
		Event: db.EventBackfillFailed, FileID: "fixed", Path: "was-unwritable.mov",
	}}); err != nil {
		t.Fatal(err)
	}

	// Reason empty: this pass's attempt succeeded.
	rec := s.newRecorder(ctx, *lib)
	rec.backfillFailure(scan.BackfillOutcome{ID: "fixed", Path: "was-unwritable.mov", Reason: ""})
	rec.close()

	got, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Event: db.EventBackfillFailed})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("findings = %+v, want the fixed file's finding retracted", got)
	}
}

func TestRecorderReplacesBackfillFailureOnStillFailingFile(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: time.Now().Unix(), Level: db.LevelWarn,
		Event: db.EventBackfillFailed, FileID: "still", Path: "stubborn.mov",
		Detail: "yesterday's failure",
	}}); err != nil {
		t.Fatal(err)
	}

	rec := s.newRecorder(ctx, *lib)
	rec.backfillFailure(scan.BackfillOutcome{ID: "still", Path: "stubborn.mov", Reason: "still not writable by kid3"})
	rec.close()

	got, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Event: db.EventBackfillFailed})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("findings = %+v, want exactly one (not a duplicate, not none)", got)
	}
	if !strings.Contains(got[0].Detail, "still not writable by kid3") {
		t.Errorf("detail = %q, want the current failure reason", got[0].Detail)
	}
}

// An edit_list_replays finding is retracted only by a check that looked at
// the edit list. Refresh and restore-metadata report truncation alone, and
// their zero-valued verdict must not read as "checked and clean".
func TestRecorderEditListRetractsOnlyWhenChecked(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: time.Now().Unix(), Level: db.LevelWarn,
		Event: db.EventEditListReplays, FileID: "f", Path: "old.mp4",
	}}); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		got, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Event: db.EventEditListReplays})
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}

	rec := s.newRecorder(ctx, *lib)
	rec.integrity(scan.Incomplete{ID: "f", Path: "old.mp4"}) // truncation only
	rec.close()
	if n := count(); n != 1 {
		t.Fatalf("after an unchecked verdict: %d findings, want the finding kept", n)
	}

	rec = s.newRecorder(ctx, *lib)
	rec.integrity(scan.Incomplete{ID: "f", Path: "old.mp4", DeepChecked: true, EditListReplays: true})
	rec.close()
	if n := count(); n != 1 {
		t.Fatalf("after a still-replaying recheck: %d findings, want exactly 1", n)
	}

	rec = s.newRecorder(ctx, *lib)
	rec.integrity(scan.Incomplete{ID: "f", Path: "old.mp4", DeepChecked: true})
	rec.close()
	if n := count(); n != 0 {
		t.Fatalf("after a clean recheck: %d findings, want it retracted", n)
	}
}

// trailing_data retracts on the same rule as edit_list_replays: only a deep
// check coming back clean.
func TestRecorderTrailingRetractsOnlyWhenChecked(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := s.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: time.Now().Unix(), Level: db.LevelWarn,
		Event: db.EventTrailingData, FileID: "f", Path: "junk.mp4",
	}}); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		got, err := s.store.ListEvents(ctx, "clips", db.EventFilter{Event: db.EventTrailingData})
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	for _, step := range []struct {
		in   scan.Incomplete
		want int
	}{
		{scan.Incomplete{ID: "f", Path: "junk.mp4"}, 1},
		{scan.Incomplete{ID: "f", Path: "junk.mp4", DeepChecked: true, TrailingJunk: 40}, 1},
		{scan.Incomplete{ID: "f", Path: "junk.mp4", DeepChecked: true}, 0},
	} {
		rec := s.newRecorder(ctx, *lib)
		rec.integrity(step.in)
		rec.close()
		if n := count(); n != step.want {
			t.Fatalf("after %+v: %d findings, want %d", step.in, n, step.want)
		}
	}
}
