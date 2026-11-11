package db

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
)

// tempStore opens a throwaway store. internal/mtest does this for every
// other package, but it imports db, so in-package tests open their own.
func tempStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func evt(library, level, path string) LibraryEvent {
	return LibraryEvent{
		Library: library, TS: 1700000000, Level: level,
		Event: EventExtractFailed, FileID: "f" + path, Path: path,
		Detail: "ffprobe: Invalid data found when processing input",
	}
}

func TestLibraryEventsRoundTrip(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()

	if err := s.AppendEvents(ctx, []LibraryEvent{
		evt("music", LevelError, "a.mp3"),
		evt("music", LevelError, "b.mp3"),
		evt("music", LevelWarn, "c.mp3"),
		evt("clips", LevelError, "other.mp4"),
	}); err != nil {
		t.Fatal(err)
	}

	// A library only ever sees its own events.
	got, err := s.ListEvents(ctx, "music", EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("ListEvents = %d events, want 3", len(got))
	}
	// Newest first, so the most recent problems are the ones on screen.
	if got[0].Path != "c.mp3" {
		t.Errorf("first = %q, want the newest (c.mp3)", got[0].Path)
	}
	if got[0].Detail == "" || got[0].FileID == "" {
		t.Errorf("detail/file_id not persisted: %+v", got[0])
	}

	if got, err = s.ListEvents(ctx, "music", EventFilter{Level: LevelWarn}); err != nil {
		t.Fatal(err)
	} else if len(got) != 1 || got[0].Path != "c.mp3" {
		t.Errorf("level filter = %+v", got)
	}

	counts, err := s.CountEvents(ctx, "music")
	if err != nil {
		t.Fatal(err)
	}
	if counts[LevelError] != 2 || counts[LevelWarn] != 1 {
		t.Errorf("CountEvents = %v", counts)
	}

	if err := s.ClearEvents(ctx, "music"); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.ListEvents(ctx, "music", EventFilter{}); len(got) != 0 {
		t.Errorf("after clear: %+v", got)
	}
	// Clearing one library must not touch another's history.
	if got, _ = s.ListEvents(ctx, "clips", EventFilter{}); len(got) != 1 {
		t.Errorf("clips history lost: %+v", got)
	}
}

// Paging is keyset on the id rather than an OFFSET, because a scan can be
// appending while a page is read and an offset would skip or repeat rows.
func TestLibraryEventsPaging(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	var batch []LibraryEvent
	for i := range 10 {
		batch = append(batch, evt("music", LevelError, fmt.Sprintf("%02d.mp3", i)))
	}
	if err := s.AppendEvents(ctx, batch); err != nil {
		t.Fatal(err)
	}

	first, err := s.ListEvents(ctx, "music", EventFilter{Limit: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 4 || first[0].Path != "09.mp3" {
		t.Fatalf("first page = %+v", first)
	}
	next, err := s.ListEvents(ctx, "music", EventFilter{Limit: 4, Before: first[3].ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(next) != 4 || next[0].Path != "05.mp3" {
		t.Fatalf("second page = %+v", next)
	}
}

func TestLibraryEventsPrune(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	var batch []LibraryEvent
	for i := range 20 {
		batch = append(batch, evt("music", LevelError, fmt.Sprintf("%02d.mp3", i)))
	}
	if err := s.AppendEvents(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneEvents(ctx, "music", 5); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListEvents(ctx, "music", EventFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("after prune: %d events, want 5", len(got))
	}
	// Prune keeps the newest, which is what describes the library now.
	if got[0].Path != "19.mp3" || got[4].Path != "15.mp3" {
		t.Errorf("pruned the wrong end: %+v", got)
	}
}

// evtAt is evt with an explicit timestamp, for age-based retention.
func evtAt(library, path string, ts int64) LibraryEvent {
	e := evt(library, LevelError, path)
	e.TS = ts
	return e
}

func TestApplyEventRetention(t *testing.T) {
	const day = int64(86400)
	now := int64(1700000000)

	tests := []struct {
		name       string
		maxEntries int
		olderThan  int64
		wantKept   int
		wantNewest string
	}{
		// Each cap is independent, and a non-positive value switches that
		// cap off rather than meaning "delete everything" — the trap that
		// kept this from being folded into PruneEvents.
		{"no caps keeps everything", 0, 0, 10, "09.mp3"},
		{"count cap only", 3, 0, 3, "09.mp3"},
		// The cutoff is exclusive (ts < olderThan), so the event landing
		// exactly on it survives: ages 9..6 go, ages 5..0 stay.
		{"age cap only", 0, now - 5*day, 6, "09.mp3"},
		{"both caps, count is tighter", 2, now - 5*day, 2, "09.mp3"},
		{"both caps, age is tighter", 8, now - 3*day, 4, "09.mp3"},
		{"negative caps are off", -1, -1, 10, "09.mp3"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tempStore(t)
			ctx := context.Background()
			var batch []LibraryEvent
			// 10 events, one per day, oldest first: 00 is 9 days old.
			for i := range 10 {
				batch = append(batch, evtAt("music", fmt.Sprintf("%02d.mp3", i), now-int64(9-i)*day))
			}
			if err := s.AppendEvents(ctx, batch); err != nil {
				t.Fatal(err)
			}
			removed, err := s.ApplyEventRetention(ctx, "music", tc.maxEntries, tc.olderThan)
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.ListEvents(ctx, "music", EventFilter{Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.wantKept {
				t.Fatalf("kept %d events, want %d: %+v", len(got), tc.wantKept, got)
			}
			if want := int64(10 - tc.wantKept); removed != want {
				t.Errorf("removed = %d, want %d", removed, want)
			}
			// Retention always keeps the newest — those describe the
			// library as it is now.
			if len(got) > 0 && got[0].Path != tc.wantNewest {
				t.Errorf("newest kept = %q, want %q", got[0].Path, tc.wantNewest)
			}
		})
	}
}

// Retention is per-library: one library's policy must not reach into
// another's history.
func TestApplyEventRetentionScopedToLibrary(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	if err := s.AppendEvents(ctx, []LibraryEvent{
		evtAt("music", "a.mp3", 1),
		evtAt("music", "b.mp3", 2),
		evtAt("clips", "c.mp4", 1),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyEventRetention(ctx, "music", 1, 0); err != nil {
		t.Fatal(err)
	}
	clips, err := s.ListEvents(ctx, "clips", EventFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(clips) != 1 {
		t.Errorf("clips kept %d events, want 1 — retention leaked across libraries", len(clips))
	}
}

func TestSweepSessions(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	now := time.Now()
	for _, sess := range []Session{
		{ID: "live", UserID: "u1", CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
		{ID: "dead", UserID: "u1", CreatedAt: now.Add(-48 * time.Hour), ExpiresAt: now.Add(-24 * time.Hour)},
	} {
		if err := s.CreateSession(ctx, sess); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := s.SweepSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("swept %d sessions, want 1", removed)
	}
	if _, err := s.GetSession(ctx, "live"); err != nil {
		t.Errorf("the unexpired session should survive: %v", err)
	}
	if _, err := s.GetSession(ctx, "dead"); err == nil {
		t.Error("the expired session should be gone")
	}
	// Idempotent: a second sweep with nothing to do removes nothing.
	if removed, err = s.SweepSessions(ctx); err != nil || removed != 0 {
		t.Errorf("second sweep = (%d, %v), want (0, nil)", removed, err)
	}
}

func TestClearEventsFor(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	if err := s.AppendEvents(ctx, []LibraryEvent{
		evt("music", LevelError, "a.mp3"),
		{Library: "music", TS: 1, Level: LevelInfo, Event: EventScanDone, Detail: "ok"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearEventsFor(ctx, "music", EventExtractFailed); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListEvents(ctx, "music", EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	// Per-file failures describe the library as it is now and are replaced
	// each scan; the scan history is a log and must survive.
	if len(got) != 1 || got[0].Event != EventScanDone {
		t.Fatalf("ClearEventsFor = %+v, want only the scan history left", got)
	}
}

// Deleting a library must take its diagnostics with it: there is no FK to
// do it (see the schema comment), so it is easy to leave orphaned rows
// describing a library that no longer exists.
func TestDeleteLibraryPurgesEvents(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	if err := s.CreateLibrary(ctx, &config.Library{
		ID: "music", Name: "Music", Path: "/m", Type: config.MediaTypeAudio,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvents(ctx, []LibraryEvent{evt("music", LevelError, "a.mp3")}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteLibrary(ctx, "music"); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListEvents(ctx, "music", EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("events outlived their library: %+v", got)
	}
}

// The diagnostics column reaches an existing database through a guarded
// ALTER, not a version bump — libraries is control-plane state that is
// never rebuilt, so this is the only way its shape ever changes.
func TestLibraryDiagnosticsColumnMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prediag.db")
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
	// Empty means "use the default", which is on — an upgraded library
	// keeps recording without anyone having to opt in.
	if got.Diagnostics != "" {
		t.Errorf("diagnostics = %q, want empty on an upgraded row", got.Diagnostics)
	}
	if !got.RecordsDiagnostics() {
		t.Error("an upgraded library should record diagnostics by default")
	}
	got.Diagnostics = config.DiagnosticsOff
	if err := s2.SaveLibrary(ctx, got); err != nil {
		t.Fatalf("SaveLibrary after migration: %v", err)
	}
	if got, _ = s2.GetLibrary(ctx, "music"); got.Diagnostics != config.DiagnosticsOff {
		t.Fatalf("diagnostics not persisted: %+v", got)
	}
	if got.RecordsDiagnostics() {
		t.Error("an opted-out library should not record diagnostics")
	}
}
