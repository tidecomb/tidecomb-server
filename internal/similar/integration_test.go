package similar

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunAgainstRealBinary exercises the whole path — argv, exec, exit code,
// JSON parse — against an actual czkawka_cli. It is skipped unless the binary
// is on PATH, so the ordinary suite stays hermetic (the parser is covered by
// captured fixtures instead), but it is the only thing that can catch an argv
// the tool rejects.
//
// Media is synthesized with ffmpeg rather than taken from a real library, per
// the repo's testing convention.
func TestRunAgainstRealBinary(t *testing.T) {
	if !Available() {
		t.Skipf("%s not on PATH", Binary)
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}

	dir := t.TempDir()
	lib := filepath.Join(dir, "lib")
	trash := filepath.Join(lib, ".tc-trash")
	if err := os.MkdirAll(trash, 0o755); err != nil {
		t.Fatal(err)
	}

	// One source image, then a lower-quality re-encode of it: different
	// bytes and different size, so csig cannot relate them — exactly the
	// case this package exists for.
	orig := filepath.Join(lib, "orig.jpg")
	run(t, "ffmpeg", "-v", "error", "-f", "lavfi",
		"-i", "testsrc2=size=800x600:duration=1:rate=1", "-frames:v", "1", "-q:v", "2", orig)
	run(t, "ffmpeg", "-v", "error", "-i", orig, "-q:v", "18",
		filepath.Join(lib, "recompressed.jpg"))

	// A copy in the trash, which must not come back as a match.
	copyFile(t, orig, filepath.Join(trash, "deleted.jpg"))

	groups, err := Run(t.Context(), Options{
		Kind: KindPhoto,
		Dirs: []string{lib},
		// Below czkawka's 16 KiB default, which the small test images fall under.
		MinSize: 1024,
	}, filepath.Join(dir, "cache"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("got %d groups, want 1: %+v", len(groups), groups)
	}
	for _, f := range groups[0].Files {
		if filepath.Base(filepath.Dir(f.Path)) == ".tc-trash" {
			t.Errorf("trashed file leaked into results: %s", f.Path)
		}
	}
	if len(groups[0].Files) != 2 {
		t.Fatalf("got %d files, want 2: %+v", len(groups[0].Files), groups[0].Files)
	}
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", name, err, out)
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// czkawka reports a scan it could not start as a CRITICAL ERROR on stdout
// and still exits 0, so without an explicit check it is indistinguishable
// from a successful run that found nothing.
func TestRunSurfacesCriticalError(t *testing.T) {
	if !Available() {
		t.Skipf("%s not on PATH", Binary)
	}
	_, err := Run(t.Context(), Options{
		Kind: KindPhoto,
		Dirs: []string{filepath.Join(t.TempDir(), "does-not-exist")},
	}, "")
	if err == nil {
		t.Fatal("a scan over a nonexistent directory reported success")
	}
	if !strings.Contains(err.Error(), "Cannot start scan") {
		t.Errorf("error did not carry czkawka's own explanation: %v", err)
	}
}
