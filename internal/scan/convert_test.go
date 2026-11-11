package scan

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
)

// These exercise ConvertContainers as a generic engine, using .mov inputs.
// No shipped caller converts .mov — it carries ratings and tags natively, and
// tagnormalize heals its keys-format metadata in place — but QuickTime is the
// only synthesizable source that actually holds a location and descriptive
// tags, so it is what proves the remux carries them across. The .avi cases in
// convert_avi_test.go cover the shipped path, and an .avi can carry no tags
// at all.
//
// synthMOV writes a tiny real .mov (via ffmpeg lavfi) carrying an ISO 6709
// location, so the conversion pass has a genuine QuickTime container to
// remux. Skips the test if ffmpeg is unavailable.
func synthMOV(t *testing.T, path, iso string) {
	t.Helper()
	args := []string{"-y", "-v", "error", "-f", "lavfi",
		"-i", "testsrc=duration=0.2:size=32x32:rate=5"}
	if iso != "" {
		args = append(args, "-metadata", "location="+iso)
	}
	args = append(args, path)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("synth mov: %v: %s", err, out)
	}
}

// movOptions is the engine configured for .mov sources with no trash dir, so
// originals are deleted — the shape the retired on-scan sweep used to have.
func movOptions() ConvertOptions {
	return ConvertOptions{Exts: []string{".mov"}}
}

func requireFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil || !mediainfo.Available() {
		t.Skip("ffmpeg/ffprobe not available")
	}
}

func TestConvertContainers(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	lib := config.Library{ID: "v", Path: dir, Type: config.MediaTypeVideo}

	// A convertible .mov with a location, and a nested one.
	synthMOV(t, filepath.Join(dir, "clip.mov"), "+12.3456-065.4321/")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	synthMOV(t, filepath.Join(dir, "sub", "nested.mov"), "")

	res, err := ConvertContainers(context.Background(), nil, lib, movOptions())
	if err != nil {
		t.Fatal(err)
	}
	if res.Converted != 2 || res.Failed != 0 || res.Skipped != 0 {
		t.Fatalf("result: %+v", res)
	}
	// Originals gone, .mp4s present.
	for _, mov := range []string{"clip.mov", "sub/nested.mov"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(mov))); !os.IsNotExist(err) {
			t.Errorf("%s should be deleted", mov)
		}
	}
	mp4 := filepath.Join(dir, "clip.mp4")
	if _, err := os.Stat(mp4); err != nil {
		t.Fatalf("clip.mp4 missing: %v", err)
	}
	// Location carried across the remux (MP4 ©xyz / `location` tag).
	lat, lon, _, acc := videoLocation(techFor(t, mp4))
	if lat == nil || lon == nil {
		t.Fatalf("converted mp4 lost its location")
	}
	if *lat < 12.34 || *lat > 12.35 || *lon > -65.43 || *lon < -65.44 {
		t.Errorf("location: %v,%v", *lat, *lon)
	}
	_ = acc
}

func TestConvertContainersCollisionAndFailure(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	lib := config.Library{ID: "v", Path: dir, Type: config.MediaTypeVideo}

	// Collision: a .mp4 sibling already exists -> skip, keep the .mov.
	synthMOV(t, filepath.Join(dir, "dup.mov"), "")
	if err := os.WriteFile(filepath.Join(dir, "dup.mp4"), []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Failure: a bogus .mov ffmpeg cannot read -> remux fails, keep the .mov,
	// leave no .mp4 behind.
	if err := os.WriteFile(filepath.Join(dir, "bad.mov"), []byte("not a video"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := ConvertContainers(context.Background(), nil, lib, movOptions())
	if err != nil {
		t.Fatal(err)
	}
	if res.Converted != 0 || res.Skipped != 1 || res.Failed != 1 {
		t.Fatalf("result: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "dup.mov")); err != nil {
		t.Error("collision should keep the original .mov")
	}
	if _, err := os.Stat(filepath.Join(dir, "bad.mov")); err != nil {
		t.Error("failed conversion should keep the original .mov")
	}
	if _, err := os.Stat(filepath.Join(dir, "bad.mp4")); !os.IsNotExist(err) {
		t.Error("failed conversion should not leave a partial .mp4")
	}
}

func TestConvertContainersOffline(t *testing.T) {
	// A missing base path is a no-op — offline libraries are never mutated.
	res, err := ConvertContainers(context.Background(), nil,
		config.Library{ID: "v", Path: "/nonexistent/path/xyz", Type: config.MediaTypeVideo},
		movOptions())
	if err != nil || res.Converted != 0 || res.Failed != 0 {
		t.Fatalf("offline should no-op: %v %+v", err, res)
	}
}

func techFor(t *testing.T, path string) mediainfo.Tech {
	t.Helper()
	tech, err := mediainfo.Probe(path)
	if err != nil {
		t.Fatalf("probe %s: %v", path, err)
	}
	return *tech
}
