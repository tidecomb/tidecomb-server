package server

import (
	"os"
	"path/filepath"
	"testing"
)

// TestPathWritable checks the access(2)-based probe: a normal directory
// is writable, one with the write bit cleared is not (the same signal a
// uid-mismatched bind mount produces, EACCES).
func TestPathWritable(t *testing.T) {
	dir := t.TempDir()
	if !pathWritable(dir) {
		t.Fatalf("fresh temp dir should be writable")
	}

	ro := filepath.Join(dir, "ro")
	if err := os.Mkdir(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	// Restore write so t.TempDir cleanup can remove it.
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
	if pathWritable(ro) {
		t.Errorf("dir without write bit should not be writable")
	}

	if pathWritable(filepath.Join(dir, "does-not-exist")) {
		t.Errorf("missing path should not be writable")
	}
}
