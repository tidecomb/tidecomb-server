package db

import (
	"context"
	"testing"
)

// TestDuplicateFiles covers csig-based duplicate grouping: only files
// whose signature is shared (count > 1) within the queried scope are
// returned, the kind filter and library scope both narrow the grouping,
// never-signed files are excluded, and an empty (non-nil) scope matches
// nothing.
func TestDuplicateFiles(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	seed(t, s, []File{
		{Library: "clips", Path: "a.mp4", Type: "video", Mtime: 1, Size: 10},
		{Library: "clips", Path: "b.mp4", Type: "video", Mtime: 2, Size: 10},
		{Library: "movies", Path: "c.mp4", Type: "video", Mtime: 3, Size: 10},
		{Library: "clips", Path: "solo.mp4", Type: "video", Mtime: 4, Size: 20},
		{Library: "clips", Path: "nosig.mp4", Type: "video", Mtime: 5, Size: 10},
		{Library: "pics", Path: "p1.jpg", Type: "photo", Mtime: 6, Size: 30},
		{Library: "pics", Path: "p2.jpg", Type: "photo", Mtime: 7, Size: 30},
		// Two empty files sharing a csig: every zero-byte file hashes the
		// same, so these must be excluded rather than form a group.
		{Library: "pics", Path: "z1.jpg", Type: "photo", Mtime: 8, Size: 0},
		{Library: "pics", Path: "z2.jpg", Type: "photo", Mtime: 9, Size: 0},
	})

	// csig is not a field on File; set it the way the scanner does.
	setCsig := func(path, csig string) {
		got, _ := s.SearchFiles(ctx, "path = ?", []any{path}, "", 0, 0)
		if len(got) != 1 {
			t.Fatalf("find %s: %d rows", path, len(got))
		}
		if err := s.ApplyPatches(ctx, []Patch{{ID: got[0].ID, Set: map[string]any{"csig": csig}}}); err != nil {
			t.Fatalf("set csig %s: %v", path, err)
		}
	}
	setCsig("a.mp4", "AAAA") // a, b, c share this signature across two libraries
	setCsig("b.mp4", "AAAA")
	setCsig("c.mp4", "AAAA")
	setCsig("solo.mp4", "BBBB") // unique -> never a duplicate
	setCsig("p1.jpg", "CCCC")   // photo duplicate pair
	setCsig("p2.jpg", "CCCC")
	setCsig("z1.jpg", "ZZZZ") // empty-file pair; excluded despite matching
	setCsig("z2.jpg", "ZZZZ")
	// nosig.mp4 is left without a csig on purpose.

	paths := func(ms []DuplicateMember) []string {
		out := make([]string, len(ms))
		for i, m := range ms {
			out[i] = m.File.Path
		}
		return out
	}
	eq := func(name string, got []DuplicateMember, want ...string) {
		t.Helper()
		gp := paths(got)
		if len(gp) != len(want) {
			t.Fatalf("%s = %v, want %v", name, gp, want)
		}
		for i := range want {
			if gp[i] != want[i] {
				t.Fatalf("%s = %v, want %v", name, gp, want)
			}
		}
	}

	// Video, no scope (admin): a, b, c share AAAA; solo (unique) and nosig
	// (unsigned) are excluded. Ordered by csig, library, path.
	got, err := s.DuplicateFiles(ctx, "video", nil)
	if err != nil {
		t.Fatalf("DuplicateFiles video: %v", err)
	}
	eq("video/all", got, "a.mp4", "b.mp4", "c.mp4")
	for _, m := range got {
		if m.Csig != "AAAA" {
			t.Errorf("csig carried wrong: %q", m.Csig)
		}
	}

	// Photo, no scope: the p1/p2 pair only — the video group must not leak,
	// and the zero-byte z1/z2 pair is excluded despite sharing a csig.
	got, _ = s.DuplicateFiles(ctx, "photo", nil)
	eq("photo/all", got, "p1.jpg", "p2.jpg")

	// Scope narrows the grouping itself: within clips alone, AAAA is shared
	// by a+b (count 2) so both return, but c is out of scope.
	got, _ = s.DuplicateFiles(ctx, "video", []string{"clips"})
	eq("video/clips", got, "a.mp4", "b.mp4")

	// Within movies alone, AAAA appears once (c only) so it is no longer a
	// duplicate — HAVING count > 1 is evaluated inside the scope.
	got, _ = s.DuplicateFiles(ctx, "video", []string{"movies"})
	eq("video/movies", got)

	// An empty (non-nil) scope means "no readable libraries" -> nothing,
	// never "all". This is the security-critical case.
	got, _ = s.DuplicateFiles(ctx, "video", []string{})
	eq("video/empty-scope", got)
}
