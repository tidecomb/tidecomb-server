package db

import (
	"context"
	"errors"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
)

func TestJobHistoryRoundTrip(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()

	for i, h := range []JobHistory{
		{JobID: "scan:music", Kind: "scan", Title: "Library scan", State: JobStateCompleted,
			Library: "music", Origin: JobOriginSchedule, StartedAt: 100, FinishedAt: 110,
			Summary: `{"mode":"pending"}`},
		{JobID: "encode:global", Kind: "encode", Title: "Batch encode", State: JobStateFailed,
			Libraries: []string{"music", "clips"}, UserID: "u1", Username: "alice",
			StartedAt: 200, FinishedAt: 210, Done: 2, Total: 5, Failed: 1, Error: "boom"},
		{JobID: "install:whisper", Kind: "install", State: JobStateCancelled,
			StartedAt: 300, FinishedAt: 310},
	} {
		if _, err := s.AddJobHistory(ctx, h); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
	}

	got, err := s.ListJobHistory(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].JobID != "install:whisper" || got[2].JobID != "scan:music" {
		t.Fatalf("want newest first, got %+v", got)
	}
	enc := got[1]
	if enc.Username != "alice" || enc.UserID != "u1" || enc.Origin != JobOriginUser ||
		len(enc.Libraries) != 2 || enc.Libraries[1] != "clips" || enc.Failed != 1 || enc.Error != "boom" {
		t.Errorf("encode row did not round-trip: %+v", enc)
	}
	if got[2].Origin != JobOriginSchedule || got[2].Summary != `{"mode":"pending"}` || got[2].Libraries != nil {
		t.Errorf("scan row did not round-trip: %+v", got[2])
	}

	// since and limit.
	if got, _ := s.ListJobHistory(ctx, 210, 0); len(got) != 2 {
		t.Errorf("since 210: got %d rows, want 2", len(got))
	}
	if got, _ := s.ListJobHistory(ctx, 0, 1); len(got) != 1 || got[0].JobID != "install:whisper" {
		t.Errorf("limit 1: got %+v", got)
	}

	// Prune by age, then clear with a future cutoff.
	if n, err := s.PruneJobHistory(ctx, 205); err != nil || n != 1 {
		t.Fatalf("prune: n=%d err=%v, want 1", n, err)
	}
	if n, err := s.PruneJobHistory(ctx, 1<<62); err != nil || n != 2 {
		t.Fatalf("clear: n=%d err=%v, want 2", n, err)
	}
}

// DeleteJobHistory chunks its id list, so a Clear over more rows than
// SQLite's bound-parameter limit still removes them all.
func TestDeleteJobHistoryChunks(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	var ids []int64
	for i := range 1203 {
		id, err := s.AddJobHistory(ctx, JobHistory{JobID: "cut:x", Kind: "cut",
			State: JobStateCompleted, StartedAt: int64(i), FinishedAt: int64(i)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	n, err := s.DeleteJobHistory(ctx, ids[:1202])
	if err != nil || n != 1202 {
		t.Fatalf("delete: n=%d err=%v", n, err)
	}
	if left, _ := s.ListJobHistory(ctx, 0, 0); len(left) != 1 || left[0].ID != ids[1202] {
		t.Errorf("left = %+v, want only the last row", left)
	}
}

// DeleteLibrary purges a library's history by hand (no FK), including a
// batch pass that named it among others.
func TestDeleteLibraryPurgesJobHistory(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	lib := config.Library{ID: "gone", Name: "Gone", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	for _, h := range []JobHistory{
		{JobID: "scan:gone", Kind: "scan", State: JobStateCompleted, Library: "gone", StartedAt: 1, FinishedAt: 2},
		{JobID: "encode:global", Kind: "encode", State: JobStateCompleted, Libraries: []string{"kept", "gone"}, StartedAt: 1, FinishedAt: 2},
		{JobID: "scan:kept", Kind: "scan", State: JobStateCompleted, Library: "kept", StartedAt: 1, FinishedAt: 2},
		{JobID: "install:x", Kind: "install", State: JobStateCompleted, StartedAt: 1, FinishedAt: 2},
	} {
		if _, err := s.AddJobHistory(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteLibrary(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	left, _ := s.ListJobHistory(ctx, 0, 0)
	if len(left) != 2 {
		t.Fatalf("want scan:kept and install:x left, got %+v", left)
	}
	for _, h := range left {
		if h.JobID != "scan:kept" && h.JobID != "install:x" {
			t.Errorf("unexpected survivor %+v", h)
		}
	}
}

func TestJobHistoryRetentionSetting(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	if on, days := s.JobHistoryRetention(ctx); !on || days != DefaultJobHistoryDays {
		t.Fatalf("default = %v/%d, want on/%d", on, days, DefaultJobHistoryDays)
	}
	if err := s.SetJobHistoryEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetJobHistoryDays(ctx, 30); err != nil {
		t.Fatal(err)
	}
	if on, days := s.JobHistoryRetention(ctx); on || days != 30 {
		t.Errorf("after set = %v/%d, want off/30", on, days)
	}
	// An out-of-range stored value reads back as the default.
	if err := s.SetSetting(ctx, SettingJobHistoryDays, "9999"); err != nil {
		t.Fatal(err)
	}
	if _, days := s.JobHistoryRetention(ctx); days != DefaultJobHistoryDays {
		t.Errorf("out-of-range days = %d, want default", days)
	}
}

// A saved output rides in with its row: nil keeps none, "" is a saved
// empty output (an encode at -v error), and HasLog reports which.
func TestJobHistoryLogRoundTrip(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	empty, text := "", "line one\nline two"
	noneID, _ := s.AddJobHistory(ctx, JobHistory{JobID: "scan:a", Kind: "scan", State: JobStateCompleted, StartedAt: 1, FinishedAt: 1})
	emptyID, _ := s.AddJobHistory(ctx, JobHistory{JobID: "encode:global", Kind: "encode", State: JobStateCompleted, StartedAt: 2, FinishedAt: 2, Log: &empty})
	textID, _ := s.AddJobHistory(ctx, JobHistory{JobID: "encode:global", Kind: "encode", State: JobStateCompleted, StartedAt: 3, FinishedAt: 3, Log: &text})

	has := map[int64]bool{}
	rows, err := s.ListJobHistory(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range rows {
		has[h.ID] = h.HasLog
	}
	if has[noneID] || !has[emptyID] || !has[textID] {
		t.Fatalf("HasLog = %v", has)
	}
	if _, err := s.JobHistoryLog(ctx, noneID); !errors.Is(err, ErrNoJobLog) {
		t.Errorf("no-log row: err = %v, want ErrNoJobLog", err)
	}
	if got, err := s.JobHistoryLog(ctx, emptyID); err != nil || got != "" {
		t.Errorf("empty log = %q, %v", got, err)
	}
	if got, err := s.JobHistoryLog(ctx, textID); err != nil || got != text {
		t.Errorf("text log = %q, %v", got, err)
	}
	if h, ok, err := s.GetJobHistory(ctx, textID); err != nil || !ok || !h.HasLog || h.StartedAt != 3 {
		t.Errorf("GetJobHistory = %+v %v %v", h, ok, err)
	}
	if _, ok, err := s.GetJobHistory(ctx, 9999); err != nil || ok {
		t.Errorf("GetJobHistory(missing) ok=%v err=%v", ok, err)
	}
}

// jobLogCount is how many saved outputs exist, orphaned or not.
func jobLogCount(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM job_history_log").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Every store path that deletes job_history rows takes their saved output
// with them (deleteOrphanJobLogs), and leaves every other row's alone.
func TestJobHistoryLogFollowsRow(t *testing.T) {
	ctx := context.Background()
	out := "ffmpeg said"
	add := func(t *testing.T, s *Store, h JobHistory) int64 {
		t.Helper()
		h.Kind, h.State, h.Log = "encode", JobStateCompleted, &out
		id, err := s.AddJobHistory(ctx, h)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	t.Run("prune", func(t *testing.T) {
		s := tempStore(t)
		add(t, s, JobHistory{JobID: "encode:global", StartedAt: 1, FinishedAt: 1})
		kept := add(t, s, JobHistory{JobID: "encode:global", StartedAt: 9, FinishedAt: 9})
		if _, err := s.PruneJobHistory(ctx, 5); err != nil {
			t.Fatal(err)
		}
		if n := jobLogCount(t, s); n != 1 {
			t.Fatalf("logs after prune = %d, want 1", n)
		}
		if _, err := s.JobHistoryLog(ctx, kept); err != nil {
			t.Errorf("kept row lost its log: %v", err)
		}
	})
	t.Run("delete", func(t *testing.T) {
		s := tempStore(t)
		gone := add(t, s, JobHistory{JobID: "encode:global", StartedAt: 1, FinishedAt: 1})
		kept := add(t, s, JobHistory{JobID: "encode:global", StartedAt: 2, FinishedAt: 2})
		if _, err := s.DeleteJobHistory(ctx, []int64{gone}); err != nil {
			t.Fatal(err)
		}
		if n := jobLogCount(t, s); n != 1 {
			t.Fatalf("logs after delete = %d, want 1", n)
		}
		if _, err := s.JobHistoryLog(ctx, kept); err != nil {
			t.Errorf("kept row lost its log: %v", err)
		}
	})
	t.Run("delete library", func(t *testing.T) {
		s := tempStore(t)
		lib := config.Library{ID: "gone", Name: "Gone", Path: t.TempDir(), Type: config.MediaTypeVideo}
		if err := s.CreateLibrary(ctx, &lib); err != nil {
			t.Fatal(err)
		}
		add(t, s, JobHistory{JobID: "encode:global", Libraries: []string{"gone"}, StartedAt: 1, FinishedAt: 1})
		kept := add(t, s, JobHistory{JobID: "encode:global", Libraries: []string{"kept"}, StartedAt: 2, FinishedAt: 2})
		if err := s.DeleteLibrary(ctx, "gone"); err != nil {
			t.Fatal(err)
		}
		if n := jobLogCount(t, s); n != 1 {
			t.Fatalf("logs after DeleteLibrary = %d, want 1", n)
		}
		if _, err := s.JobHistoryLog(ctx, kept); err != nil {
			t.Errorf("kept row lost its log: %v", err)
		}
	})
}
