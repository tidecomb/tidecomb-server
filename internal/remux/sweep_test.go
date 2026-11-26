package remux

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// write creates a file with the given age, so a test can express "this
// temp was abandoned two days ago" without waiting.
func write(t *testing.T, path string, age time.Duration) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestSweepOrphans(t *testing.T) {
	root := t.TempDir()

	// Abandoned temps, one per prefix, spread over subdirectories because
	// a temp is created beside its destination — anywhere in the library.
	old := []string{
		filepath.Join(root, ".convert-123.mp4"),
		filepath.Join(root, "Album", ".chapout-456.mp4"),
		filepath.Join(root, "Album", "Disc 1", ".tagnorm-789.m4a"),
		filepath.Join(root, ".chapmeta-abc.txt"),
		// The three found by finding 5: subwrite.Write, subwrite.WriteTrack
		// and thumbembed.Apply all call Run with no Dst, so these land
		// beside the library file being edited, not in scratch space.
		filepath.Join(root, "Movies", ".subout-def.mp4"),
		filepath.Join(root, "Movies", ".subedit-ghi.mp4"),
		filepath.Join(root, "Movies", ".thumbembed-jkl.mp4"),
	}
	for _, p := range old {
		write(t, p, 48*time.Hour)
	}

	// A temp young enough that a remux may still be writing it.
	fresh := filepath.Join(root, ".convert-running.mp4")
	write(t, fresh, time.Minute)

	// Real media, and an unrelated dotfile, neither of which is ours.
	keep := []string{
		filepath.Join(root, "song.m4a"),
		filepath.Join(root, "Album", "video.mp4"),
		filepath.Join(root, ".DS_Store"),
		filepath.Join(root, "convert-not-a-temp.mp4"), // no leading dot
	}
	for _, p := range keep {
		write(t, p, 72*time.Hour)
	}

	res, err := SweepOrphans(root, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != len(old) {
		t.Errorf("removed %d temps, want %d", res.Removed, len(old))
	}
	if res.Bytes != int64(len(old)*len("payload")) {
		t.Errorf("freed %d bytes, want %d", res.Bytes, len(old)*len("payload"))
	}
	for _, p := range old {
		if exists(p) {
			t.Errorf("%s should have been swept", filepath.Base(p))
		}
	}
	if !exists(fresh) {
		t.Error("a temp younger than the threshold must survive — a remux may still hold it open")
	}
	for _, p := range keep {
		if !exists(p) {
			t.Errorf("%s is not ours and must be left alone", filepath.Base(p))
		}
	}
}

// The library's own trash is a dot directory full of files a user
// deliberately kept. The sweep must never descend into it, even though a
// trashed name could coincidentally match a temp prefix.
func TestSweepOrphansSkipsDotDirectories(t *testing.T) {
	root := t.TempDir()
	trashed := filepath.Join(root, ".tc-trash", "Album", ".convert-old.mp4")
	write(t, trashed, 100*24*time.Hour)
	alsoTrashed := filepath.Join(root, ".tc-trash", "song.m4a")
	write(t, alsoTrashed, 100*24*time.Hour)

	res, err := SweepOrphans(root, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 0 {
		t.Errorf("removed %d entries from inside a dot directory, want 0", res.Removed)
	}
	if !exists(trashed) || !exists(alsoTrashed) {
		t.Error("the sweep descended into .tc-trash")
	}
}

// A paused upload's staged file is old by design — a client can resume
// days later — so age is exactly the wrong signal for it, and the only
// thing standing between this sweep and someone's in-flight backup is the
// dot-directory rule. Named explicitly so a future change to the skip
// cannot silently start eating uploads.
func TestSweepOrphansSkipsUploadStaging(t *testing.T) {
	root := t.TempDir()
	staged := filepath.Join(root, ".tc-staging", "0123456789abcdef01234567.mp4")
	write(t, staged, 100*24*time.Hour)

	res, err := SweepOrphans(root, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 0 {
		t.Errorf("removed %d staged uploads, want 0", res.Removed)
	}
	if !exists(staged) {
		t.Error("the sweep deleted an in-flight upload from .tc-staging")
	}
}

// A root that is itself dot-prefixed must still be swept: the skip is
// about descending into dot directories found *within* the library, and
// bailing on the root would silently disable the sweep.
func TestSweepOrphansSweepsDotRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, ".hidden-library")
	orphan := filepath.Join(root, ".convert-1.mp4")
	write(t, orphan, 48*time.Hour)

	res, err := SweepOrphans(root, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 1 {
		t.Fatalf("removed %d, want 1 — a dot-prefixed root must still be swept", res.Removed)
	}
}

func TestSweepOrphansMissingRoot(t *testing.T) {
	// An offline library is caught by the caller, but the sweep must
	// return an error rather than reporting a successful empty sweep.
	if _, err := SweepOrphans(filepath.Join(t.TempDir(), "nope"), time.Hour); err == nil {
		t.Error("sweeping a missing root should error, not report success")
	}
}

func TestSweepOrphansDefaultsAge(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, ".convert-fresh.mp4"), time.Hour)
	write(t, filepath.Join(root, ".convert-stale.mp4"), MinOrphanAge+time.Hour)

	// A non-positive threshold means "use the safe default", not "delete
	// everything regardless of age".
	res, err := SweepOrphans(root, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 1 {
		t.Errorf("removed %d with a zero threshold, want 1 (the default age applies)", res.Removed)
	}
}
