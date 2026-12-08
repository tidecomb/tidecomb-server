package db

import (
	"context"
	"fmt"
	"testing"
)

// cond is a condition finding on one file.
func cond(library, event, level, fileID, path string, ts int64) LibraryEvent {
	return LibraryEvent{
		Library: library, TS: ts, Level: level, Event: event,
		FileID: fileID, Path: path, Detail: event + " detail",
	}
}

// Retention trims incidents and history but never a finding about a file's
// condition (TC-0231): an untouched file is never re-checked by an ordinary
// scan, so a pruned finding would vanish while the damage stayed.
func TestRetentionKeepsConditionEvents(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	const now, day = int64(1700000000), int64(86400)

	// Conditions first and old, so both caps would take them.
	batch := []LibraryEvent{
		cond("videos", EventMediaIncomplete, LevelError, "f1", "a.mp4", now-400*day),
		cond("videos", EventTrailingData, LevelWarn, "f2", "b.mp4", now-400*day),
		cond("videos", EventEditListReplays, LevelWarn, "f3", "c.mp4", now-400*day),
		cond("videos", EventBackfillFailed, LevelWarn, "f4", "d.mp4", now-400*day),
	}
	// Then ten history rows, one a day, the oldest 9 days old.
	for i := range 10 {
		batch = append(batch, evtAt("videos", fmt.Sprintf("%02d.mp4", i), now-int64(9-i)*day))
	}
	if err := s.AppendEvents(ctx, batch); err != nil {
		t.Fatal(err)
	}

	// Age cap drops 9..6 days old (4 rows); count cap 3 then keeps 3 of the
	// remaining 6 history rows. The conditions survive both and do not count
	// against the 3.
	removed, err := s.ApplyEventRetention(ctx, "videos", 3, now-5*day)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 7 {
		t.Errorf("removed = %d, want 7", removed)
	}
	got, err := s.ListEvents(ctx, "videos", EventFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var conds, history int
	for _, e := range got {
		if e.Event == EventExtractFailed {
			history++
		} else {
			conds++
		}
	}
	if conds != 4 || history != 3 {
		t.Errorf("kept %d conditions and %d history rows, want 4 and 3: %+v", conds, history, got)
	}

	// PruneEvents follows the same rule; keep <= 0 is still a full clear.
	if err := s.PruneEvents(ctx, "videos", 1); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ListEvents(ctx, "videos", EventFilter{Limit: 100}); len(got) != 5 {
		t.Errorf("after PruneEvents(1): %d rows, want 4 conditions + 1", len(got))
	}
	if err := s.PruneEvents(ctx, "videos", 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ListEvents(ctx, "videos", EventFilter{Limit: 100}); len(got) != 0 {
		t.Errorf("after PruneEvents(0): %d rows, want none", len(got))
	}
}

func TestListDamaged(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	if err := s.AppendEvents(ctx, []LibraryEvent{
		// One file, two findings: one file in the count.
		cond("videos", EventTrailingData, LevelWarn, "v1", "b.mp4", 1),
		cond("videos", EventEditListReplays, LevelWarn, "v1", "b.mp4", 2),
		cond("videos", EventMediaIncomplete, LevelError, "v2", "z.mp4", 3),
		cond("movies", EventTrailingData, LevelWarn, "m1", "a.mp4", 4),
		// Not damage: excluded.
		cond("videos", EventBackfillFailed, LevelWarn, "v3", "c.mp4", 5),
		cond("videos", EventExtractFailed, LevelError, "v4", "d.mp4", 6),
		// A library the caller did not ask for.
		cond("music", EventMediaIncomplete, LevelError, "x1", "e.m4a", 7),
		// A repeat of a kind already held: the newest wins, shown once.
		cond("videos", EventTrailingData, LevelWarn, "v1", "moved/b.mp4", 8),
	}); err != nil {
		t.Fatal(err)
	}

	got, total, err := s.ListDamaged(ctx, []string{"videos", "movies"}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 || len(got) != 3 {
		t.Fatalf("total %d, %d files, want 3 and 3: %+v", total, len(got), got)
	}
	// Errors first, then library, then path.
	order := []string{"v2", "m1", "v1"}
	for i, want := range order {
		if got[i].FileID != want {
			t.Fatalf("order = %+v, want %v", got, order)
		}
	}
	v1 := got[2]
	if v1.Path != "moved/b.mp4" {
		t.Errorf("path = %q, want the newest finding's", v1.Path)
	}
	if len(v1.Findings) != 2 {
		t.Fatalf("v1 findings = %+v, want 2 (one per kind)", v1.Findings)
	}
	for _, f := range v1.Findings {
		if f.Event == EventTrailingData && f.TS != 8 {
			t.Errorf("repeated kind kept ts %d, want the newest (8)", f.TS)
		}
	}

	// The cap bounds the files, never the total.
	got, total, err = s.ListDamaged(ctx, []string{"videos", "movies"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 || len(got) != 1 || got[0].FileID != "v2" {
		t.Errorf("capped: total %d, files %+v", total, got)
	}

	// No libraries, no query, nothing.
	got, total, err = s.ListDamaged(ctx, nil, 100)
	if err != nil || total != 0 || len(got) != 0 {
		t.Errorf("no libraries: %+v %d %v", got, total, err)
	}
}
