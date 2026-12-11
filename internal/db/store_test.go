package db

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// openTest opens a fresh on-disk store in a temp dir (SQLite needs a
// real file for WAL; :memory: would not share across pooled conns).
func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func ip(i int) *int { return &i }

func seed(t *testing.T, s *Store, files []File) {
	t.Helper()
	ctx := context.Background()
	for _, f := range files {
		if f.ID == "" {
			f.ID = NewID()
		}
		doc, _ := json.Marshal(f)
		if _, err := s.db.ExecContext(ctx, "INSERT INTO files(id, doc) VALUES(?, ?)", f.ID, string(doc)); err != nil {
			t.Fatalf("seed %s: %v", f.Path, err)
		}
	}
}

func TestSearchAndCount(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	seed(t, s, []File{
		{Library: "clips", Path: "a/x.mp4", Type: "video", Genre: "Funk", Rating: ip(3)},
		{Library: "clips", Path: "a/y.mp4", Type: "video"},
		{Library: "music", Path: "b/z.m4a", Type: "audio", Genre: "Jazz"},
	})

	// genre exact, case-insensitive.
	got, err := s.SearchFiles(ctx, "genre = ? COLLATE NOCASE", []any{"funk"}, "", 0, 0)
	if err != nil || len(got) != 1 || got[0].Path != "a/x.mp4" {
		t.Fatalf("genre search: %v got=%v", err, got)
	}
	// missing genre -> IS NULL.
	n, err := s.CountFiles(ctx, "library = ? AND genre IS NULL", []any{"clips"})
	if err != nil || n != 1 {
		t.Fatalf("missing genre: %v n=%d (want 1)", err, n)
	}
	// order by library,path across libraries.
	all, _ := s.SearchFiles(ctx, "", nil, "", 0, 0)
	if len(all) != 3 || all[0].Library != "clips" || all[2].Library != "music" {
		t.Fatalf("order: %v", all)
	}
}

func TestApplyPatchesSubdocReplace(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id := NewID()
	seed(t, s, []File{{
		ID: id, Library: "clips", Path: "a/x.mp4", Type: "video", Genre: "Funk",
		Video: &VideoMeta{Duration: 10, VideoCodec: "h264"},
	}})

	// Metadata re-extract: change genre, clear rating(absent), replace the
	// video subdoc with one that has no video_codec, and null the others.
	err := s.ApplyPatches(ctx, []Patch{{
		ID:             id,
		Set:            map[string]any{"genre": "Soul", "video": map[string]any{"duration": 12.0}},
		Unset:          []string{"audio", "photo"},
		ReplaceSubdocs: true,
	}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	got, _ := s.SearchFiles(ctx, "id = ?", []any{id}, "", 0, 0)
	f := got[0]
	if f.Genre != "Soul" {
		t.Errorf("genre = %q, want Soul", f.Genre)
	}
	if f.Video == nil || f.Video.Duration != 12 {
		t.Errorf("video duration not replaced: %+v", f.Video)
	}
	if f.Video != nil && f.Video.VideoCodec != "" {
		t.Errorf("stale video_codec survived subdoc replace: %q", f.Video.VideoCodec)
	}
}

func TestApplyPatchesScalarMergeKeepsSubdocs(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id := NewID()
	seed(t, s, []File{{
		ID: id, Library: "clips", Path: "a/x.mp4", Type: "video", Rating: ip(4),
		Video: &VideoMeta{Duration: 10, VideoCodec: "h264"},
	}})
	// Bulk tag edit: set genre, clear rating; must NOT touch the subdoc.
	err := s.ApplyPatches(ctx, []Patch{{
		ID: id, Set: map[string]any{"genre": "Soul"}, Unset: []string{"rating"},
	}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	got, _ := s.SearchFiles(ctx, "id = ?", []any{id}, "", 0, 0)
	f := got[0]
	if f.Genre != "Soul" || f.Rating != nil {
		t.Errorf("scalar patch wrong: genre=%q rating=%v", f.Genre, f.Rating)
	}
	if f.Video == nil || f.Video.VideoCodec != "h264" {
		t.Errorf("subdoc should be untouched by scalar merge: %+v", f.Video)
	}
}

func TestUpsertFilesPreservesIDAndMetadata(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	// New file.
	if err := s.UpsertFiles(ctx, "clips", 100, []FileStat{{Path: "a/x.mp4", Size: 5, Mtime: 50, Type: "video"}}); err != nil {
		t.Fatalf("upsert new: %v", err)
	}
	first, _ := s.SearchFiles(ctx, "", nil, "", 0, 0)
	origID := first[0].ID
	// Add metadata (phase 2).
	if err := s.ApplyPatches(ctx, []Patch{{ID: origID, Set: map[string]any{"genre": "Funk"}}}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	// Re-scan same path with new mtime: id and genre must survive.
	if err := s.UpsertFiles(ctx, "clips", 200, []FileStat{{Path: "a/x.mp4", Size: 7, Mtime: 88, Type: "video"}}); err != nil {
		t.Fatalf("upsert existing: %v", err)
	}
	got, _ := s.SearchFiles(ctx, "", nil, "", 0, 0)
	if len(got) != 1 {
		t.Fatalf("want 1 row, got %d", len(got))
	}
	f := got[0]
	if f.ID != origID {
		t.Errorf("id changed on rescan: %s -> %s", origID, f.ID)
	}
	if f.Genre != "Funk" {
		t.Errorf("metadata lost on rescan: genre=%q", f.Genre)
	}
	if f.Mtime != 88 || f.Size != 7 || f.LastSeen != 200 {
		t.Errorf("stats not refreshed: %+v", f)
	}
}

func TestPurgeStale(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	s.UpsertFiles(ctx, "clips", 100, []FileStat{{Path: "a/x.mp4", Type: "video"}, {Path: "a/y.mp4", Type: "video"}})
	// Re-see only x at generation 200.
	s.UpsertFiles(ctx, "clips", 200, []FileStat{{Path: "a/x.mp4", Type: "video"}})
	n, err := s.PurgeStale(ctx, "clips", 200)
	if err != nil || n != 1 {
		t.Fatalf("purge: %v n=%d (want 1)", err, n)
	}
	got, _ := s.SearchFiles(ctx, "", nil, "", 0, 0)
	if len(got) != 1 || got[0].Path != "a/x.mp4" {
		t.Fatalf("wrong survivor: %v", got)
	}
}

func TestBatchSummary(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	seed(t, s, []File{
		{Library: "clips", Path: "a/1.mp4", Genre: "Funk", Rating: ip(3), Comment: "great clip", Date: "2021"},
		{Library: "clips", Path: "a/2.mp4", Genre: "Soul", Rating: ip(3), Date: "2021"}, // no comment
		{Library: "clips", Path: "a/3.mp4", Genre: "Funk, Live", Date: "2021"},          // comma in value; no rating, no comment
	})
	row, err := s.BatchSummary(ctx, "library = ?", []any{"clips"}, []string{"clips"})
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if row.Count != 3 || row.Editable != 3 {
		t.Errorf("count=%d editable=%d", row.Count, row.Editable)
	}
	if len(row.Genre) != 3 || row.GenreNull {
		t.Errorf("distinct genres: %v null=%v (want 3, comma-safe, no null)", row.Genre, row.GenreNull)
	}
	// rating: two files rated 3, one file has no rating at all -> distinct
	// set {3} but RatingNull must be true (this is a mixed selection, not
	// uniformly rated 3 — the bug this test guards against).
	if len(row.Rating) != 1 || row.Rating[0] != 3 || !row.RatingNull {
		t.Errorf("rating summary: vals=%v null=%v (want [3] null=true)", row.Rating, row.RatingNull)
	}
	// comment: one file has a comment, two don't -> distinct set of size 1
	// but CommentNull must be true, so the caller reports this as mixed
	// rather than "every file shares this comment".
	if len(row.Comment) != 1 || row.Comment[0] != "great clip" || !row.CommentNull {
		t.Errorf("comment summary: vals=%v null=%v (want ['great clip'] null=true)", row.Comment, row.CommentNull)
	}
	// date: all three share "2021" and none are missing -> uniform.
	if len(row.Date) != 1 || row.Date[0] != "2021" || row.DateNull {
		t.Errorf("date summary: vals=%v null=%v (want ['2021'] null=false)", row.Date, row.DateNull)
	}
}

func TestTreeChildren(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	seed(t, s, []File{
		{Library: "clips", Path: "a/x.mp4"},
		{Library: "clips", Path: "a/sub/y.mp4"},
		{Library: "clips", Path: "a/sub/z.mp4"},
		{Library: "clips", Path: "b/w.mp4"},
	})
	kids, err := s.TreeChildren(ctx, "clips", "a/")
	if err != nil {
		t.Fatalf("tree: %v", err)
	}
	if len(kids) != 1 || kids[0].Name != "sub" || kids[0].Files != 2 || kids[0].HasChildren {
		t.Fatalf("tree children: %+v", kids)
	}
}

func TestUsersAndSessions(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	hash, _ := HashPassword("secretpw")
	u := &User{Username: "alice", PasswordHash: hash, Admin: true, Roles: map[string]string{"clips": RoleViewer}}
	if err := s.CreateUser(ctx, u); err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := s.CreateUser(ctx, &User{Username: "alice", PasswordHash: hash}); !IsUniqueViolation(err) {
		t.Fatalf("expected unique violation, got %v", err)
	}
	got, err := s.GetUserByUsername(ctx, "alice")
	if err != nil || !got.Admin || got.Roles["clips"] != RoleViewer || !got.CheckPassword("secretpw") {
		t.Fatalf("get user: %v %+v", err, got)
	}
	ok, _ := s.OtherAdminExists(ctx, got.ID)
	if ok {
		t.Errorf("no other admin should exist")
	}
}

// A purged file takes its per-file diagnostics with it; a surviving file's
// findings and library-level events stay.
func TestPurgeStaleDropsVanishedFilesEvents(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	s.UpsertFiles(ctx, "clips", 100, []FileStat{{Path: "keep.mp4", Type: "video"}, {Path: "gone.mp4", Type: "video"}})
	ids := map[string]string{}
	for _, f := range mustSearch(t, s) {
		ids[f.Path] = f.ID
	}
	if err := s.AppendEvents(ctx, []LibraryEvent{
		{Library: "clips", TS: 1, Level: LevelError, Event: EventMediaIncomplete, FileID: ids["keep.mp4"], Path: "keep.mp4"},
		{Library: "clips", TS: 1, Level: LevelError, Event: EventMediaIncomplete, FileID: ids["gone.mp4"], Path: "gone.mp4"},
		{Library: "clips", TS: 1, Level: LevelInfo, Event: EventScanDone},
	}); err != nil {
		t.Fatal(err)
	}
	s.UpsertFiles(ctx, "clips", 200, []FileStat{{Path: "keep.mp4", Type: "video"}})
	if _, err := s.PurgeStale(ctx, "clips", 200); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListEvents(ctx, "clips", EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, e := range got {
		paths = append(paths, e.Event+":"+e.Path)
	}
	if len(got) != 2 {
		t.Fatalf("events after purge = %v; want keep.mp4's finding and scan_done", paths)
	}
	for _, e := range got {
		if e.Path == "gone.mp4" {
			t.Errorf("vanished file's finding survived the purge: %v", paths)
		}
	}
}

func mustSearch(t *testing.T, s *Store) []File {
	t.Helper()
	got, err := s.SearchFiles(context.Background(), "", nil, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// The video detail fields round-trip, and a record written before they
// existed decodes with them zero (absent), not an error.
func TestVideoMetaDetailRoundTrip(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	full, old := NewID(), NewID()
	seed(t, s, []File{
		{ID: full, Library: "clips", Path: "a/ten.mp4", Type: "video", Video: &VideoMeta{
			Duration: 5, VideoCodec: "hevc", Profile: "Main 10", Level: 150, PixFmt: "yuv420p10le",
			BitDepth: 10, FrameRate: 23.98, ColorRange: "tv", ColorSpace: "bt2020nc",
			ColorTransfer: "smpte2084", ColorPrimaries: "bt2020"}},
		{ID: old, Library: "clips", Path: "a/old.mp4", Type: "video",
			Video: &VideoMeta{Duration: 5, VideoCodec: "h264"}},
	})
	got, err := s.SearchFiles(ctx, "id = ?", []any{full}, "", 0, 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("search: %v %d", err, len(got))
	}
	if g, w := *got[0].Video, (VideoMeta{Duration: 5, VideoCodec: "hevc", Profile: "Main 10", Level: 150,
		PixFmt: "yuv420p10le", BitDepth: 10, FrameRate: 23.98, ColorRange: "tv", ColorSpace: "bt2020nc",
		ColorTransfer: "smpte2084", ColorPrimaries: "bt2020"}); !reflect.DeepEqual(g, w) {
		t.Errorf("round trip: %+v", g)
	}
	got, _ = s.SearchFiles(ctx, "id = ?", []any{old}, "", 0, 0)
	b, _ := json.Marshal(got[0].Video)
	if strings.Contains(string(b), "pix_fmt") || strings.Contains(string(b), "profile") {
		t.Errorf("old record grew detail fields: %s", b)
	}
}
