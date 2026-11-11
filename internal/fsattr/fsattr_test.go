package fsattr

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// write creates path with the given content and mode, backdating its mtime
// so a rewrite is unambiguously detectable without sleeping.
func write(t *testing.T, path, content string, mode os.FileMode, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // umask can shave bits off WriteFile
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func stat(t *testing.T, path string) (os.FileMode, time.Time) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm(), st.ModTime()
}

// TestPreserveInPlaceRewrite is the kid3 shape: the file is edited in place.
// mode is restored; mtime is deliberately left as the edit produced it,
// which is why write() below backdates the *edit's* mtime too — otherwise
// this test couldn't tell "restored to the original" from "OS default (now)"
// apart from "left alone".
func TestPreserveInPlaceRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.m4a")
	original := time.Unix(1_600_000_000, 0)
	edited := time.Unix(1_700_000_000, 0)
	write(t, path, "original", 0o644, original)

	restore, err := Preserve(path)
	if err != nil {
		t.Fatalf("Preserve: %v", err)
	}
	write(t, path, "edited!!", 0o644, edited)
	restore()

	mode, mtime := stat(t, path)
	if !mtime.Equal(edited) {
		t.Errorf("mtime = %v, want %v (the edit's mtime, left alone)", mtime, edited)
	}
	if mode != 0o644 {
		t.Errorf("mode = %v, want 0644", mode)
	}
	// The point is to hide the mode change, not the edit.
	if b, _ := os.ReadFile(path); string(b) != "edited!!" {
		t.Errorf("content = %q, want the edited bytes", b)
	}
}

// TestPreserveTempRename is the chapterwrite/tagnormalize shape: the
// original is replaced wholesale by an os.CreateTemp (mode 0600) renamed
// over it, so mode must be restored onto the new file. mtime is left as the
// rename produced it (the temp file's own mtime).
func TestPreserveTempRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.mp4")
	original := time.Unix(1_600_000_000, 0)
	write(t, path, "original", 0o644, original)

	restore, err := Preserve(path)
	if err != nil {
		t.Fatalf("Preserve: %v", err)
	}

	tmp, err := os.CreateTemp(dir, ".chapout-*")
	if err != nil {
		t.Fatal(err)
	}
	tmp.WriteString("remuxed")
	tmp.Close()
	if err := os.Rename(tmp.Name(), path); err != nil {
		t.Fatal(err)
	}
	// Without the restore this is what the user would be left with.
	if mode, _ := stat(t, path); mode != 0o600 {
		t.Fatalf("precondition: temp mode = %v, want 0600", mode)
	}
	_, mtimeBeforeRestore := stat(t, path)

	restore()

	mode, mtime := stat(t, path)
	if !mtime.Equal(mtimeBeforeRestore) {
		t.Errorf("mtime = %v, want %v (the temp's own mtime, left alone)", mtime, mtimeBeforeRestore)
	}
	if mode != 0o644 {
		t.Errorf("mode = %v, want 0644 restored onto the replacement", mode)
	}
}

// TestPreserveToCrossPath is the container-conversion shape: the result is
// written under a *different name* (a.avi becomes a.mp4) and the source is
// then removed. Preserve would close over the source path and restore onto a
// file that no longer exists — a silent no-op leaving the converted file
// with the temp's 0600 mode.
func TestPreserveToCrossPath(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.avi")
	dst := filepath.Join(dir, "a.mp4")
	want := time.Unix(1_600_000_000, 0)
	write(t, src, "original", 0o644, want)

	restore, err := PreserveTo(src, dst)
	if err != nil {
		t.Fatalf("PreserveTo: %v", err)
	}

	// Convert: a temp becomes the new file, the source goes away.
	tmp, err := os.CreateTemp(dir, ".convert-*")
	if err != nil {
		t.Fatal(err)
	}
	tmp.WriteString("converted")
	tmp.Close()
	if err := os.Rename(tmp.Name(), dst); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	_, mtimeBeforeRestore := stat(t, dst)

	restore()

	mode, mtime := stat(t, dst)
	if !mtime.Equal(mtimeBeforeRestore) {
		t.Errorf("mtime = %v, want %v (the converted file's own mtime, left alone)", mtime, mtimeBeforeRestore)
	}
	if mode != 0o644 {
		t.Errorf("mode = %v, want 0644 carried across the name change", mode)
	}
}

// TestPreserveMissingFile checks the contract callers rely on: restore is
// non-nil even on error, so it can be deferred unconditionally.
func TestPreserveMissingFile(t *testing.T) {
	restore, err := Preserve(filepath.Join(t.TempDir(), "nope.mp4"))
	if err == nil {
		t.Error("Preserve on a missing file: want an error")
	}
	if restore == nil {
		t.Fatal("restore is nil; callers defer it unconditionally")
	}
	restore() // must not panic
}
