package trash

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// trashed writes a file directly into the library's trash, the state a
// prior delete leaves behind.
func trashed(t *testing.T, lib, rel, content string, age time.Duration) {
	t.Helper()
	p := filepath.Join(Root(lib), filepath.FromSlash(rel))
	write(t, p, content)
	when := time.Now().Add(-age)
	if err := os.Chtimes(p, when, when); err != nil {
		t.Fatal(err)
	}
}

func TestListEmptyWhenNeverDeletedFrom(t *testing.T) {
	lib := t.TempDir()
	got, err := List(lib, 100)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got.Count != 0 || got.Bytes != 0 || got.Truncated {
		t.Errorf("List = %+v, want an empty listing", got)
	}
	// Callers serialize this straight to JSON, where nil would be null.
	if got.Entries == nil {
		t.Error("Entries is nil, want an empty slice")
	}
}

func TestListReportsTotalsNewestFirst(t *testing.T) {
	lib := t.TempDir()
	trashed(t, lib, "clips/2024/beach.mp4", "aaaaa", 2*time.Hour)
	trashed(t, lib, "clips/hike.mp4", "bb", time.Hour)
	trashed(t, lib, "music/x.m4a", "c", 0)

	got, err := List(lib, 100)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got.Count != 3 {
		t.Errorf("Count = %d, want 3", got.Count)
	}
	if got.Bytes != 8 {
		t.Errorf("Bytes = %d, want 8", got.Bytes)
	}
	if got.Truncated {
		t.Error("Truncated is set for a complete listing")
	}
	want := []string{"music/x.m4a", "clips/hike.mp4", "clips/2024/beach.mp4"}
	for i, w := range want {
		if got.Entries[i].Path != w {
			t.Errorf("entry %d = %q, want %q (newest first)", i, got.Entries[i].Path, w)
		}
	}
	if got.Entries[0].Size != 1 {
		t.Errorf("size = %d, want 1", got.Entries[0].Size)
	}
}

// TestListTotalsSurviveTheLimit is the point of separating the two: the
// library page reports the space in use without fetching every entry.
func TestListTotalsSurviveTheLimit(t *testing.T) {
	lib := t.TempDir()
	trashed(t, lib, "a.mp4", "aaaa", 3*time.Hour)
	trashed(t, lib, "b.mp4", "bbbb", 2*time.Hour)
	trashed(t, lib, "c.mp4", "cccc", time.Hour)

	for _, limit := range []int{1, 0, -1} {
		got, err := List(lib, limit)
		if err != nil {
			t.Fatalf("List(%d): %v", limit, err)
		}
		if got.Count != 3 || got.Bytes != 12 {
			t.Errorf("List(%d) totals = %d/%d, want 3/12", limit, got.Count, got.Bytes)
		}
		if !got.Truncated {
			t.Errorf("List(%d) is not marked truncated", limit)
		}
		wantEntries := 0
		if limit > 0 {
			wantEntries = limit
		}
		if len(got.Entries) != wantEntries {
			t.Errorf("List(%d) returned %d entries, want %d", limit, len(got.Entries), wantEntries)
		}
	}
}

func TestResolveRefusesEscapes(t *testing.T) {
	lib := t.TempDir()
	for _, rel := range []string{
		"",
		".",
		"..",
		"../../etc/passwd",
		"clips/../../outside.mp4",
		filepath.Join(lib, "clips", "beach.mp4"), // absolute
	} {
		if _, err := Resolve(lib, rel); !errors.Is(err, ErrOutsideTrash) {
			t.Errorf("Resolve(%q) = %v, want ErrOutsideTrash", rel, err)
		}
	}

	got, err := Resolve(lib, "clips/2024/beach.mp4")
	if err != nil {
		t.Fatalf("Resolve on a normal path: %v", err)
	}
	if want := filepath.Join(Root(lib), "clips", "2024", "beach.mp4"); got != want {
		t.Errorf("Resolve = %q, want %q", got, want)
	}
}

func TestRemovePrunesEmptyParentsButKeepsTheRoot(t *testing.T) {
	lib := t.TempDir()
	trashed(t, lib, "clips/2024/beach.mp4", "aaaaa", 0)
	trashed(t, lib, "clips/hike.mp4", "bb", 0)

	n, err := Remove(lib, "clips/2024/beach.mp4")
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if n != 5 {
		t.Errorf("Remove freed %d bytes, want 5", n)
	}
	if _, err := os.Stat(filepath.Join(Root(lib), "clips", "2024")); !errors.Is(err, os.ErrNotExist) {
		t.Error("the emptied directory was left behind")
	}
	// Its parent still holds a file, so it stays.
	if _, err := os.Stat(filepath.Join(Root(lib), "clips")); err != nil {
		t.Errorf("a directory that still holds a file was pruned: %v", err)
	}

	if _, err := Remove(lib, "clips/hike.mp4"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(Root(lib)); err != nil {
		t.Errorf("the trash root was pruned: %v", err)
	}
}

func TestRemoveReportsAStaleListing(t *testing.T) {
	lib := t.TempDir()
	trashed(t, lib, "clips/beach.mp4", "a", 0)
	if _, err := Remove(lib, "clips/gone.mp4"); err == nil {
		t.Error("removing a path that is not there succeeded")
	}
	if _, err := Remove(lib, "clips"); err == nil {
		t.Error("removing a directory succeeded")
	}
}

// TestRemoveCannotReachOutsideTheTrash is the containment guarantee: a
// client-supplied path must never touch the library it was deleted from.
func TestRemoveCannotReachOutsideTheTrash(t *testing.T) {
	lib := t.TempDir()
	keep := filepath.Join(lib, "clips", "keep.mp4")
	write(t, keep, "still here")
	trashed(t, lib, "clips/beach.mp4", "a", 0)

	if _, err := Remove(lib, "../clips/keep.mp4"); !errors.Is(err, ErrOutsideTrash) {
		t.Errorf("Remove of an escaping path = %v, want ErrOutsideTrash", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("a live library file was destroyed: %v", err)
	}
}

func TestEmptyDestroysEverythingAndReportsIt(t *testing.T) {
	lib := t.TempDir()
	trashed(t, lib, "clips/2024/beach.mp4", "aaaaa", 0)
	trashed(t, lib, "music/x.m4a", "bb", 0)
	keep := filepath.Join(lib, "clips", "keep.mp4")
	write(t, keep, "still here")

	held, err := Empty(lib)
	if err != nil {
		t.Fatalf("Empty: %v", err)
	}
	if held.Count != 2 || held.Bytes != 7 {
		t.Errorf("Empty reported %d files / %d bytes, want 2/7", held.Count, held.Bytes)
	}
	if _, err := os.Stat(Root(lib)); !errors.Is(err, os.ErrNotExist) {
		t.Error("the trash directory survived")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("Empty reached outside the trash: %v", err)
	}

	// Emptying a trash that is already gone is not an error, and the next
	// delete recreates the directory.
	if _, err := Empty(lib); err != nil {
		t.Errorf("Empty on an absent trash: %v", err)
	}
	if _, err := Retire(lib, keep); err != nil {
		t.Errorf("retiring after an empty: %v", err)
	}
}
