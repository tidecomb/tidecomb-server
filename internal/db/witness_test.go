package db

import (
	"context"
	"testing"
)

func i64p(i int64) *int64 { return &i }

// pendingPaths runs PendingFiles and returns just the paths, sorted by the
// insertion order the query yields, for terse assertions.
func pendingPaths(t *testing.T, s *Store, library string, force bool) []string {
	t.Helper()
	rows, err := s.PendingFiles(context.Background(), library, force)
	if err != nil {
		t.Fatalf("PendingFiles: %v", err)
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Path
	}
	return out
}

func has(paths []string, want string) bool {
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}

// TestPendingFilesWitness covers the extraction witness: a file is pending
// when either half of (meta_mtime, meta_size) has drifted from its current
// stat, or is absent entirely.
func TestPendingFilesWitness(t *testing.T) {
	s := openTest(t)

	seed(t, s, []File{
		// Witness matches the stat exactly — not pending.
		{Library: "clips", Path: "settled.mp4", Type: "video",
			Mtime: 100, Size: 500, MetaMtime: i64p(100), MetaSize: i64p(500)},
		// Classic case: the file was rewritten and mtime advanced.
		{Library: "clips", Path: "mtime-drift.mp4", Type: "video",
			Mtime: 200, Size: 500, MetaMtime: i64p(100), MetaSize: i64p(500)},
		// The case this witness exists for: an external tool wrote tags with
		// the modification time preserved (exiftool -P, rsync --times, cp -p),
		// so only the byte count moved. Under an mtime-only predicate this
		// file was reported as "updated" by the walk and then silently never
		// re-extracted.
		{Library: "clips", Path: "size-drift.mp4", Type: "video",
			Mtime: 100, Size: 900, MetaMtime: i64p(100), MetaSize: i64p(500)},
		// Never extracted at all.
		{Library: "clips", Path: "virgin.mp4", Type: "video", Mtime: 100, Size: 500},
		// Extracted before meta_size existed. A NULL comparison is falsy in
		// SQL, so without the explicit IS NULL arm this row would be skipped
		// forever rather than backfilled.
		{Library: "clips", Path: "legacy.mp4", Type: "video",
			Mtime: 100, Size: 500, MetaMtime: i64p(100)},
		// Another library's drifted file must not leak into these results.
		{Library: "music", Path: "other.m4a", Type: "audio",
			Mtime: 200, Size: 500, MetaMtime: i64p(100), MetaSize: i64p(500)},
	})

	got := pendingPaths(t, s, "clips", false)
	want := []string{"mtime-drift.mp4", "size-drift.mp4", "virgin.mp4", "legacy.mp4"}
	if len(got) != len(want) {
		t.Fatalf("pending = %v, want exactly %v", got, want)
	}
	for _, w := range want {
		if !has(got, w) {
			t.Errorf("pending %v missing %q", got, w)
		}
	}
	if has(got, "settled.mp4") {
		t.Errorf("pending %v includes a file whose witness matches", got)
	}
	if has(got, "other.m4a") {
		t.Errorf("pending %v leaked a row from another library", got)
	}

	// force (--refresh-all) ignores the witness entirely.
	if all := pendingPaths(t, s, "clips", true); len(all) != 5 {
		t.Fatalf("forced pending = %v, want all 5 clips rows", all)
	}
}

// TestPendingFilesReturnsStat checks the projection the scanner extracts
// against: the witness it stamps afterwards is built from these values, so
// a wrong size here would silently leave every file permanently pending.
func TestPendingFilesReturnsStat(t *testing.T) {
	s := openTest(t)
	seed(t, s, []File{
		{Library: "clips", Path: "a.mp4", Type: "video", Mtime: 1234, Size: 5678},
	})

	rows, err := s.PendingFiles(context.Background(), "clips", false)
	if err != nil || len(rows) != 1 {
		t.Fatalf("PendingFiles: %v rows=%d", err, len(rows))
	}
	if rows[0].Mtime != 1234 || rows[0].Size != 5678 {
		t.Fatalf("row = mtime %d size %d, want 1234/5678", rows[0].Mtime, rows[0].Size)
	}
}

// TestSignedFiles covers the --verify projection, including rows that have
// never had a signature computed.
func TestSignedFiles(t *testing.T) {
	s := openTest(t)
	seed(t, s, []File{
		{Library: "clips", Path: "a.mp4", Type: "video", Mtime: 1, Size: 2},
		{Library: "clips", Path: "b.mp4", Type: "video", Mtime: 3, Size: 4},
		{Library: "music", Path: "c.m4a", Type: "audio", Mtime: 5, Size: 6},
	})
	// csig is not a field on File (it rides along in the JSON document via
	// json_patch), so set it the way the scanner does.
	ctx := context.Background()
	rows, _ := s.PendingFiles(ctx, "clips", true)
	for _, r := range rows {
		if r.Path == "a.mp4" {
			if err := s.ApplyPatches(ctx, []Patch{{ID: r.ID, Set: map[string]any{"csig": "deadbeef"}}}); err != nil {
				t.Fatal(err)
			}
		}
	}

	got, err := s.SignedFiles(ctx, "clips")
	if err != nil || len(got) != 2 {
		t.Fatalf("SignedFiles: %v len=%d want 2", err, len(got))
	}
	for _, f := range got {
		switch f.Path {
		case "a.mp4":
			if f.Csig != "deadbeef" || f.Mtime != 1 || f.Size != 2 {
				t.Errorf("a.mp4 = %+v, want csig deadbeef mtime 1 size 2", f)
			}
		case "b.mp4":
			// No signature stored: comes back empty rather than being dropped,
			// so verify can queue it (it needs one for move detection).
			if f.Csig != "" {
				t.Errorf("b.mp4 csig = %q, want empty", f.Csig)
			}
		default:
			t.Errorf("unexpected row %q", f.Path)
		}
	}
}

// TestFileIDsForLibrary is the per-library "Clear hover preview cache"
// action's id source: it must return every file in the named library and
// nothing from another one.
func TestFileIDsForLibrary(t *testing.T) {
	s := openTest(t)
	seed(t, s, []File{
		{Library: "clips", Path: "a.mp4", Type: "video", Mtime: 1, Size: 2},
		{Library: "clips", Path: "b.mp4", Type: "video", Mtime: 3, Size: 4},
		{Library: "music", Path: "c.m4a", Type: "audio", Mtime: 5, Size: 6},
	})
	ctx := context.Background()

	ids, err := s.FileIDsForLibrary(ctx, "clips")
	if err != nil {
		t.Fatalf("FileIDsForLibrary: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("FileIDsForLibrary(clips) len = %d, want 2", len(ids))
	}

	empty, err := s.FileIDsForLibrary(ctx, "no-such-library")
	if err != nil {
		t.Fatalf("FileIDsForLibrary: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("FileIDsForLibrary(no-such-library) len = %d, want 0", len(empty))
	}
}
