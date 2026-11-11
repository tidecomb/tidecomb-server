package scan

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/trash"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// synthCutClip builds a real MP4 with deliberately irregular forced
// keyframes, mirroring internal/keyframes' own fixture (finding 1: an
// evenly-spaced fixture cannot catch a bug in keyframe selection).
func synthCutClip(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=10:duration=8",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=8",
		"-force_key_frames", "0,1.5,3.0,5.0",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
}

// TestCutFileInPlace covers "Save cut": the trimmed result lands at the
// exact original path, the id and every other record field are preserved
// (RefreshFile re-derives size/duration), and the original bytes survive
// under the library's trash rather than being destroyed.
func TestCutFileInPlace(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthCutClip(t, src)
	originalBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	// Scan only discovers the file; metadata (duration, rating, ...) is a
	// separate pass, the same two-step the production scheduler runs
	// (see thumbembed_test.go's identical Scan-then-RefreshMetadata).
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2}); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)
	if before.Video == nil || before.Video.Duration < 7 {
		t.Fatalf("fixture did not index as an 8s video: %+v", before.Video)
	}

	rng := videocut.Range{Start: 1.5, End: 5.0}
	out, err := CutFile(ctx, s, lib, before.ID, rng, false, nil)
	if err != nil {
		t.Fatalf("CutFile: %v", err)
	}
	if out.NewID != "" {
		t.Errorf("in-place cut must not mint a second record, got NewID=%q", out.NewID)
	}

	// The record kept its id and its path.
	after := oneFile(t, s)
	if after.ID != before.ID {
		t.Errorf("record id changed: %s -> %s", before.ID, after.ID)
	}
	if after.Path != "clip.mp4" {
		t.Errorf("path = %q, want clip.mp4 (an in-place cut must not rename the file)", after.Path)
	}
	if after.Video == nil {
		t.Fatal("video metadata missing after cut")
	}
	if d := after.Video.Duration; d < 3.3 || d > 3.7 {
		t.Errorf("duration after cut = %v, want ~3.5s (the [1.5,5.0) range)", d)
	}

	// The original bytes survive in trash rather than being destroyed.
	trashed := filepath.Join(lib.Path, trash.Dir, "clip.mp4")
	trashedBytes, err := os.ReadFile(trashed)
	if err != nil {
		t.Fatalf("original should be retired into %s: %v", trash.Dir, err)
	}
	if !bytes.Equal(originalBytes, trashedBytes) {
		t.Error("the retired original must be byte-identical to what was there before the cut")
	}

	// The file at the library path is now the trimmed result, not the
	// original: its size differs, since it is a real ~3.5s subset.
	cutBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(cutBytes) >= len(originalBytes) {
		t.Errorf("cut output (%d bytes) should be smaller than the original (%d bytes)", len(cutBytes), len(originalBytes))
	}
}

// TestCutFileSaveAsNew covers "Save as new": the original is left
// completely untouched, keeps its own record, and a second record is
// minted for the new sibling file.
func TestCutFileSaveAsNew(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthCutClip(t, src)
	originalBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	// Scan only discovers the file; metadata (duration, rating, ...) is a
	// separate pass, the same two-step the production scheduler runs
	// (see thumbembed_test.go's identical Scan-then-RefreshMetadata).
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2}); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	rng := videocut.Range{Start: 1.5, End: 5.0}
	out, err := CutFile(ctx, s, lib, before.ID, rng, true, nil)
	if err != nil {
		t.Fatalf("CutFile: %v", err)
	}
	if out.NewID == "" || out.NewID == before.ID {
		t.Fatalf("save-as-new must mint a distinct second id, got %q", out.NewID)
	}
	wantPath := "clip (cut).mp4"
	if out.NewPath != wantPath {
		t.Errorf("NewPath = %q, want %q", out.NewPath, wantPath)
	}

	// The original is untouched: same bytes, same record, no trash entry.
	afterOriginalBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(originalBytes, afterOriginalBytes) {
		t.Error("save-as-new must leave the original file byte-identical")
	}
	if _, err := os.Stat(filepath.Join(lib.Path, trash.Dir)); !os.IsNotExist(err) {
		t.Error("save-as-new must not retire anything to trash")
	}

	// The new file exists, is indexed, and is the trimmed subset.
	newAbs := filepath.Join(lib.Path, wantPath)
	newBytes, err := os.ReadFile(newAbs)
	if err != nil {
		t.Fatalf("new file should exist at %s: %v", newAbs, err)
	}
	if len(newBytes) >= len(originalBytes) {
		t.Errorf("new file (%d bytes) should be smaller than the original (%d bytes)", len(newBytes), len(originalBytes))
	}
	newRec, ok := fileByID(t, s, out.NewID)
	if !ok {
		t.Fatalf("new record %s should be indexed", out.NewID)
	}
	if newRec.Path != wantPath {
		t.Errorf("new record path = %q, want %q", newRec.Path, wantPath)
	}
	if newRec.Video == nil {
		t.Fatal("new record has no video metadata")
	}
	if d := newRec.Video.Duration; d < 3.3 || d > 3.7 {
		t.Errorf("new record duration = %v, want ~3.5s", d)
	}
}

// TestCutFileRestoresRating confirms the rating survives an in-place cut
// (ffmpeg's -c copy silently drops the 'rate' atom otherwise), the same
// contract chapterwrite.Write and thumbembed.Apply already carry.
func TestCutFileRestoresRating(t *testing.T) {
	requireFFmpeg(t)
	if _, err := exec.LookPath("kid3-cli"); err != nil {
		t.Skip("kid3-cli not installed")
	}
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthCutClip(t, src)
	if out, err := exec.Command("kid3-cli", "-c", "set rating 80", src).CombinedOutput(); err != nil {
		t.Fatalf("kid3-cli set rating: %v: %s", err, out)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	// Scan only discovers the file; metadata (duration, rating, ...) is a
	// separate pass, the same two-step the production scheduler runs
	// (see thumbembed_test.go's identical Scan-then-RefreshMetadata).
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2}); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)
	if before.Rating == nil || *before.Rating <= 0 {
		t.Fatalf("fixture rating did not index: %+v", before.Rating)
	}

	rng := videocut.Range{Start: 0, End: 3.0}
	if _, err := CutFile(ctx, s, lib, before.ID, rng, false, before.Rating); err != nil {
		t.Fatalf("CutFile: %v", err)
	}

	got := strings.TrimSpace(runOutput(t, "kid3-cli", "-c", "get rating", src))
	if got != "80" {
		t.Errorf("rating after cut = %q, want 80", got)
	}
}

func fileByID(t *testing.T, s *db.Store, id string) (db.File, bool) {
	t.Helper()
	files, err := s.SearchFiles(context.Background(), "", nil, "", 0, 0)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	for _, f := range files {
		if f.ID == id {
			return f, true
		}
	}
	return db.File{}, false
}

func runOutput(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return string(out)
}
