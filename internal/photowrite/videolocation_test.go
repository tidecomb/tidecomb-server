package photowrite

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/geo"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
)

// synthVideo writes a one-second clip in the given container.
func synthVideo(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	out, err := exec.Command("ffmpeg", "-y", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=d=1:s=64x64", "-pix_fmt", "yuv420p", path).CombinedOutput()
	if err != nil {
		t.Fatalf("synthesizing %s: %v: %s", name, err, out)
	}
	return path
}

// readLocation re-reads a file's location through the same path the scanner
// uses — mediainfo.Probe, then geo.ParseISO6709 over the container tags —
// rather than through exiftool, which would only prove exiftool agrees with
// itself.
func readLocation(t *testing.T, path string) (lat, lon float64, ok bool) {
	t.Helper()
	tech, err := mediainfo.Probe(path)
	if err != nil {
		t.Fatalf("probing %s: %v", path, err)
	}
	iso := tech.Tags["location"]
	if iso == "" {
		iso = tech.Tags["com.apple.quicktime.location.iso6709"]
	}
	if iso == "" {
		return 0, 0, false
	}
	lat, lon, _, ok = geo.ParseISO6709(iso)
	return lat, lon, ok
}

func TestWriteLocationRoundTripVideo(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("exiftool not installed")
	}
	dir := t.TempDir()

	// ⚠️ The coordinate is asymmetric in sign, magnitude and integer part, so
	// a latitude/longitude transposition cannot pass by coincidence — the
	// same rule internal/geo's own tests follow, and for the same reason: a
	// transposed pin looks like a map bug rather than a write bug.
	for _, c := range []struct {
		name     string
		write    string
		lat, lon float64
	}{
		{"n.mp4", "41.40338, 2.17403", 41.40338, 2.17403},
		{"s.mp4", "-33.8688, 151.2093", -33.8688, 151.2093},
		{"cuba.mov", "23.1364, -82.3496", 23.1364, -82.3496},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := synthVideo(t, dir, c.name)
			if err := WriteLocation(path, c.write); err != nil {
				t.Fatalf("WriteLocation: %v", err)
			}
			lat, lon, ok := readLocation(t, path)
			if !ok {
				t.Fatal("no location read back")
			}
			if !closeEnough(lat, c.lat) || !closeEnough(lon, c.lon) {
				t.Errorf("round trip: wrote %q, read back (%v, %v), want (%v, %v)",
					c.write, lat, lon, c.lat, c.lon)
			}
		})
	}
}

func TestWriteLocationClears(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("exiftool not installed")
	}
	path := synthVideo(t, t.TempDir(), "c.mp4")
	if err := WriteLocation(path, "41.40338, 2.17403"); err != nil {
		t.Fatalf("seeding: %v", err)
	}
	if _, _, ok := readLocation(t, path); !ok {
		t.Fatal("seed did not take, so the clear proves nothing")
	}
	if err := WriteLocation(path, ""); err != nil {
		t.Fatalf("clearing: %v", err)
	}
	if lat, lon, ok := readLocation(t, path); ok {
		t.Errorf("location survived the clear: (%v, %v)", lat, lon)
	}
}

// A container that cannot carry the atoms must fail loudly. An edit that
// silently wrote nothing would look like it worked until the next scan.
func TestWriteLocationRejectsContainerThatCannotHoldIt(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("exiftool not installed")
	}
	path := synthVideo(t, t.TempDir(), "x.avi")
	err := WriteLocation(path, "41.40338, 2.17403")
	if err == nil {
		t.Fatal("writing a location to an AVI should fail, not silently do nothing")
	}
	t.Logf("reported: %v", err)
}

func TestValidateLocationRejectsBadInputWithoutTouchingAFile(t *testing.T) {
	for _, bad := range []string{
		`41°24'12.2"N 2°10'26.5"E`, // DMS, rejected by name rather than guessed at
		"91.0, 2.0",                // latitude out of range
		"41.40338",                 // only one value
		"here, there",
	} {
		if err := ValidateLocation(bad); err == nil {
			t.Errorf("ValidateLocation(%q) = nil, want an error", bad)
		}
	}
	for _, good := range []string{
		"41.40338, 2.17403",
		"38.64779 -90.50964", // space-separated, the form pinned by a field report
		"",                   // clearing is valid
	} {
		if err := ValidateLocation(good); err != nil {
			t.Errorf("ValidateLocation(%q) = %v, want nil", good, err)
		}
	}
}
