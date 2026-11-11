package scan

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/smartcut"
	"github.com/tidecomb/tidecomb-server/internal/trash"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// synthSmartCutClip mirrors synthCutClip with more forced keyframes, so a
// smart cut request can land off-keyframe at both ends with a real
// lossless middle between them — the interesting case neither
// TestCutFileInPlace's nor TestCutFileSaveAsNew's own fixture (only 4
// keyframes) can exercise.
func synthSmartCutClip(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25:duration=8",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=8",
		"-force_key_frames", "0,1.5,3.0,4.0,5.0,7.0",
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
}

var smartTestProfile = encodeprofile.Profile{
	Name: "test", Codec: encodeprofile.CodecH264,
	CRF: 18, AudioBitrate: encodeprofile.AudioBitrate128,
}

// TestCutFileSmartInPlace covers "Save cut" through CutFileSmart with a
// range off-keyframe at both ends (2.0 sits between 1.5/3.0, 6.0 between
// 5.0/7.0) — the id-preserving commit path must behave identically to
// CutFile's own, regardless of which package produced the trimmed bytes.
func TestCutFileSmartInPlace(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthSmartCutClip(t, src)
	originalBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2}); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)
	if before.Video == nil || before.Video.Duration < 7 {
		t.Fatalf("fixture did not index as an 8s video: %+v", before.Video)
	}

	rng := videocut.Range{Start: 2.0, End: 6.0}
	out, plan, err := CutFileSmart(ctx, s, lib, before.ID, rng, false, smartTestProfile, nil, smartcut.WriteOptions{})
	if err != nil {
		t.Fatalf("CutFileSmart: %v", err)
	}
	if !plan.HeadEncode || !plan.TailEncode {
		t.Fatalf("test range should have required both a head and tail encode: %+v", plan)
	}
	if out.NewID != "" {
		t.Errorf("in-place cut must not mint a second record, got NewID=%q", out.NewID)
	}

	after := oneFile(t, s)
	if after.ID != before.ID {
		t.Errorf("record id changed: %s -> %s", before.ID, after.ID)
	}
	if after.Path != "clip.mp4" {
		t.Errorf("path = %q, want clip.mp4", after.Path)
	}
	if after.Video == nil {
		t.Fatal("video metadata missing after cut")
	}
	if d := after.Video.Duration; d < 3.5 || d > 4.5 {
		t.Errorf("duration after cut = %v, want ~4.0s (the [2.0,6.0) range)", d)
	}

	trashed := filepath.Join(lib.Path, trash.Dir, "clip.mp4")
	trashedBytes, err := os.ReadFile(trashed)
	if err != nil {
		t.Fatalf("original should be retired into %s: %v", trash.Dir, err)
	}
	if !bytes.Equal(originalBytes, trashedBytes) {
		t.Error("the retired original must be byte-identical to what was there before the cut")
	}
}

// TestCutFileSmartSaveAsNew covers "Save as new" through CutFileSmart: the
// original is left untouched and a second record is minted, exactly like
// CutFile's own save-as-new verb.
func TestCutFileSmartSaveAsNew(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mp4")
	synthSmartCutClip(t, src)
	originalBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2}); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	rng := videocut.Range{Start: 2.0, End: 6.0}
	out, _, err := CutFileSmart(ctx, s, lib, before.ID, rng, true, smartTestProfile, nil, smartcut.WriteOptions{})
	if err != nil {
		t.Fatalf("CutFileSmart: %v", err)
	}
	if out.NewID == "" || out.NewID == before.ID {
		t.Fatalf("save-as-new must mint a distinct second id, got %q", out.NewID)
	}

	afterOriginalBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(originalBytes, afterOriginalBytes) {
		t.Error("save-as-new must leave the original file byte-identical")
	}

	newRec, ok := fileByID(t, s, out.NewID)
	if !ok {
		t.Fatalf("new record %s should be indexed", out.NewID)
	}
	if newRec.Video == nil {
		t.Fatal("new record has no video metadata")
	}
	if d := newRec.Video.Duration; d < 3.5 || d > 4.5 {
		t.Errorf("new record duration = %v, want ~4.0s", d)
	}
}
