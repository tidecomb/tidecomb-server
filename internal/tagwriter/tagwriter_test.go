package tagwriter

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/tagnormalize"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// TestWriteNormalizingRecreatesNoMetadataFile is the integration proof that
// WriteNormalizing's self-heal chain actually reaches tagnormalize.Recreate:
// a plain in-place write fails on a FormatNone file (there is no box for
// kid3 to write into), and the self-heal must give it one and retry rather
// than returning the original failure. Requires ffmpeg and kid3-cli.
func TestWriteNormalizingRecreatesNoMetadataFile(t *testing.T) {
	if !tagnormalize.Available() || !tagwrite.Available() {
		t.Skip("ffmpeg or kid3-cli not installed")
	}
	dir := t.TempDir()
	bare := filepath.Join(dir, "bare.mov")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=d=1:s=64x64", "-pix_fmt", "yuv420p",
		"-map_metadata", "-1", bare).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth: %v: %s", err, out)
	}
	if f, err := mp4tags.MetaFormat(bare); err != nil || f != mp4tags.FormatNone {
		t.Fatalf("precondition: format = %v (err %v), want none", f, err)
	}

	title := "Recovered Title"
	if _, err := WriteNormalizing(bare, tagwrite.Fields{Title: &title}, tagwrite.WhenResizing); err != nil {
		t.Fatalf("WriteNormalizing: %v", err)
	}

	tags, err := mp4tags.ParseFile(bare)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if tags.Title != title {
		t.Errorf("title = %q, want %q", tags.Title, title)
	}
}
