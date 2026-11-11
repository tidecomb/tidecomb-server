package staging

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// SafeExt is a security boundary: the filename is client-supplied and the
// result lands in a path on the server's disk.
func TestSafeExtRejectsAnythingButAlphanumerics(t *testing.T) {
	for _, name := range []string{
		"../../etc/passwd",
		"photo.jp/g",
		"photo.jp\\g",
		"photo..",
		"photo.",
		"photo",
		"photo.a b",
		"photo.<script>",
		"photo." + string(make([]byte, 40)),
	} {
		if got := SafeExt(name); got != "" {
			t.Errorf("SafeExt(%q) = %q, want \"\"", name, got)
		}
	}
}

func TestSafeExtKeepsOrdinaryExtensions(t *testing.T) {
	cases := map[string]string{
		"IMG_0001.HEIC":  ".HEIC",
		"clip.mp4":       ".mp4",
		"a/b/c/song.m4a": ".m4a",
		"raw.CR2":        ".CR2",
		"archive.tar.gz": ".gz",
	}
	for in, want := range cases {
		if got := SafeExt(in); got != want {
			t.Errorf("SafeExt(%q) = %q, want %q", in, got, want)
		}
	}
}

// A traversal attempt in the declared filename must not reach the path.
func TestPathIsBuiltFromTheSessionIDNotTheFilename(t *testing.T) {
	root := "/lib"
	got := Path(root, "0123456789abcdef01234567", SafeExt("../../../etc/passwd"))
	want := filepath.Join(root, Dir, "0123456789abcdef01234567")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRelRefusesStagingAndEscapes(t *testing.T) {
	root := t.TempDir()

	if _, err := Rel(root, filepath.Join(root, Dir, "x.mp4")); !errors.Is(err, ErrInStaging) {
		t.Errorf("staged path: got %v, want ErrInStaging", err)
	}
	if _, err := Rel(root, filepath.Join(root, "..", "outside.mp4")); !errors.Is(err, ErrEscapes) {
		t.Errorf("escaping path: got %v, want ErrEscapes", err)
	}
	got, err := Rel(root, filepath.Join(root, "Album", "a.mp4"))
	if err != nil || got != "Album/a.mp4" {
		t.Errorf("ordinary path: got %q, %v", got, err)
	}
}

// A missing staging directory means nothing has been uploaded, which is
// the common case, not an error.
func TestUsageOnMissingDirectory(t *testing.T) {
	bytes, files, err := Usage(t.TempDir())
	if err != nil || bytes != 0 || files != 0 {
		t.Fatalf("got %d bytes, %d files, %v", bytes, files, err)
	}
}

func TestUsageTotalsStagedBytes(t *testing.T) {
	root := t.TempDir()
	if err := Ensure(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(Path(root, "aaa", ".mp4"), make([]byte, 512), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(Path(root, "bbb", ".heic"), make([]byte, 128), 0o644); err != nil {
		t.Fatal(err)
	}
	bytes, files, err := Usage(root)
	if err != nil {
		t.Fatal(err)
	}
	if bytes != 640 || files != 2 {
		t.Fatalf("got %d bytes, %d files, want 640/2", bytes, files)
	}
}

// Abandoning a session that never received a byte is normal.
func TestRemoveIsIdempotent(t *testing.T) {
	root := t.TempDir()
	if err := Remove(root, "never-existed", ".mp4"); err != nil {
		t.Fatalf("removing a missing staged file: %v", err)
	}
}
