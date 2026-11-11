package trash

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// write creates a file with content, making parent directories.
func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRelRefusesEscapesAndTrash(t *testing.T) {
	root := t.TempDir()
	cases := []struct {
		name string
		src  string
		want error
	}{
		{"outside the root", filepath.Join(filepath.Dir(root), "elsewhere.mp4"), ErrEscapes},
		{"parent traversal", filepath.Join(root, "..", "x.mp4"), ErrEscapes},
		{"the trash itself", filepath.Join(root, Dir), ErrAlreadyTrashed},
		{"inside the trash", filepath.Join(root, Dir, "clips", "x.mp4"), ErrAlreadyTrashed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Rel(root, c.src); !errors.Is(err, c.want) {
				t.Errorf("Rel(%q) = %v, want %v", c.src, err, c.want)
			}
		})
	}

	got, err := Rel(root, filepath.Join(root, "clips", "2024", "beach.mp4"))
	if err != nil {
		t.Fatalf("Rel on a normal path: %v", err)
	}
	if got != "clips/2024/beach.mp4" {
		t.Errorf("Rel = %q, want a slash path", got)
	}
}

func TestRetireMirrorsPath(t *testing.T) {
	lib := t.TempDir()
	src := filepath.Join(lib, "clips", "2024", "beach.mp4")
	write(t, src, "first")

	dst, err := Retire(lib, src)
	if err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if dst != Dir+"/clips/2024/beach.mp4" {
		t.Errorf("Retire = %q, want the mirrored path", dst)
	}
	if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
		t.Error("the source should be gone")
	}
	body, err := os.ReadFile(filepath.Join(lib, filepath.FromSlash(dst)))
	if err != nil {
		t.Fatalf("read trashed file: %v", err)
	}
	if string(body) != "first" {
		t.Errorf("trashed file holds %q, want the original bytes", body)
	}
}

// TestRetireNeverClobbers is the bug the old convert.go retire() had: a
// bare os.Rename destroyed the earlier file at the same relative path.
func TestRetireNeverClobbers(t *testing.T) {
	lib := t.TempDir()
	src := filepath.Join(lib, "clips", "beach.mp4")

	write(t, src, "first")
	if _, err := Retire(lib, src); err != nil {
		t.Fatalf("first retire: %v", err)
	}
	write(t, src, "second")
	dst, err := Retire(lib, src)
	if err != nil {
		t.Fatalf("second retire: %v", err)
	}

	if dst != Dir+"/clips/beach (2).mp4" {
		t.Errorf("second Retire = %q, want a suffixed name", dst)
	}
	first, err := os.ReadFile(filepath.Join(lib, Dir, "clips", "beach.mp4"))
	if err != nil {
		t.Fatalf("the first trashed file is gone: %v", err)
	}
	if string(first) != "first" {
		t.Errorf("the first trashed file holds %q — it was clobbered", first)
	}
	second, err := os.ReadFile(filepath.Join(lib, filepath.FromSlash(dst)))
	if err != nil {
		t.Fatal(err)
	}
	if string(second) != "second" {
		t.Errorf("the second trashed file holds %q", second)
	}
}

func TestRetirePreservesMode(t *testing.T) {
	lib := t.TempDir()
	src := filepath.Join(lib, "clips", "beach.mp4")
	write(t, src, "bytes")
	if err := os.Chmod(src, 0o640); err != nil {
		t.Fatal(err)
	}

	dst, err := Retire(lib, src)
	if err != nil {
		t.Fatalf("Retire: %v", err)
	}
	st, err := os.Stat(filepath.Join(lib, filepath.FromSlash(dst)))
	if err != nil {
		t.Fatal(err)
	}
	// The 0o600 placeholder must not survive the rename.
	if st.Mode().Perm() != 0o640 {
		t.Errorf("trashed file mode = %o, want 640", st.Mode().Perm())
	}
}

// TestRetireToAbsoluteTrash covers `tidecomb convert --trash-dir` pointing
// somewhere outside the library.
func TestRetireToAbsoluteTrash(t *testing.T) {
	lib := t.TempDir()
	away := t.TempDir()
	src := filepath.Join(lib, "clips", "beach.avi")
	write(t, src, "bytes")

	dst, err := RetireTo(away, lib, src)
	if err != nil {
		t.Fatalf("RetireTo: %v", err)
	}
	if !filepath.IsAbs(dst) {
		t.Errorf("RetireTo returned %q, want an absolute path for an outside trash", dst)
	}
	if _, err := os.Stat(filepath.Join(away, "clips", "beach.avi")); err != nil {
		t.Errorf("the file did not land in the configured trash: %v", err)
	}
}

func TestRetireRefusesAlreadyTrashed(t *testing.T) {
	lib := t.TempDir()
	src := filepath.Join(lib, Dir, "clips", "beach.mp4")
	write(t, src, "bytes")

	if _, err := Retire(lib, src); !errors.Is(err, ErrAlreadyTrashed) {
		t.Errorf("Retire of a trashed file = %v, want ErrAlreadyTrashed", err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Error("the refused file should be untouched")
	}
}
