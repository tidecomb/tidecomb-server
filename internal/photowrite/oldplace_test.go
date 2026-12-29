package photowrite

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// place matches a tag that says where a file was taken; direction and time are
// not among them.
var place = regexp.MustCompile(`(?m)^\[(GPS|XMP\S*|UserData|Keys|ItemList)\] +(GPS(Lat|Long|Coord|Alt|HPos|Area|Dest|Proc)|Location)\S* +: .*$`)

func runTool(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", name, err, out)
	}
	return string(out)
}

func places(t *testing.T, path string) string {
	t.Helper()
	return strings.Join(place.FindAllString(runTool(t, "exiftool", "-G1", "-a", "-s", "-n", path), -1), "\n")
}

// A new location replaces every trace of the old one and clearing it leaves
// none, wherever a phone, an editor or ffmpeg put it (TC-0255).
func TestLocationLeavesNoOldPlace(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("exiftool not installed")
	}
	xmp := []string{"-XMP-exif:GPSLatitude=41.4034", "-XMP-exif:GPSLongitude=-2.174", "-XMP-exif:GPSAltitude=9"}
	video := append([]string{"-api", "QuickTimeHandler=1", "-Keys:GPSCoordinates=41.4034, -2.174", "-UserData:GPSCoordinates=41.4034, -2.174",
		"-ItemList:GPSCoordinates=41.4034, -2.174", "-Keys:LocationName=Home", "-Keys:LocationAccuracyHorizontal=5", "-Keys:LocationNote=n",
		"-Keys:Make=Cam"}, xmp...)
	photo := append([]string{"-EXIF:GPSLatitude=41.4034", "-EXIF:GPSLatitudeRef=N", "-EXIF:GPSLongitude=2.174", "-EXIF:GPSLongitudeRef=W",
		"-EXIF:GPSAltitude=9", "-EXIF:GPSDestLatitude=41", "-EXIF:GPSDestLatitudeRef=N", "-EXIF:GPSAreaInformation=x",
		"-EXIF:GPSHPositioningError=4", "-EXIF:GPSImgDirection=90", "-EXIF:Make=Cam"}, xmp...)
	write := func(path, value string) error { return Write(path, Fields{GPS: &value}) }
	for _, c := range []struct {
		name  string
		make  []string // for ffmpeg
		tags  []string // for exiftool
		write func(path, value string) error
		kept  string
	}{
		{"loci.mp4", nil, video, WriteLocation, "Make"},
		{"phone.mov", nil, video, WriteLocation, "Make"},
		{"keys.mp4", []string{"-movflags", "use_metadata_tags", "-metadata", "make=Cam"}, nil, WriteLocation, "Make"},
		{"a.jpg", []string{"-frames:v", "1"}, photo, write, "GPSImgDirection"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), c.name)
			args := append([]string{"-v", "error", "-f", "lavfi", "-i", "testsrc=d=1:s=64x64", "-pix_fmt", "yuvj420p",
				"-metadata", "location=+41.4034-002.1740/"}, c.make...)
			runTool(t, "ffmpeg", append(args, path)...)
			if c.tags != nil {
				runTool(t, "exiftool", append(append([]string{"-q", "-overwrite_original"}, c.tags...), path)...)
			}
			if !strings.Contains(places(t, path), "41.4") {
				t.Fatal("the test file has no location")
			}
			if err := c.write(path, "-33.8688, -70.6"); err != nil {
				t.Fatal(err)
			}
			got := places(t, path)
			for _, old := range []string{"41", "2.17", "Home", "Altitude", "Error", "Accuracy", "Area", "Note"} {
				if strings.Contains(got, old) {
					t.Errorf("%q of the old place is left:\n%s", old, got)
				}
			}
			if !strings.Contains(got, "33.8688") || !strings.Contains(got, "70.6") {
				t.Errorf("the new location is missing:\n%s", got)
			}
			if err := c.write(path, ""); err != nil {
				t.Fatal(err)
			}
			if got := places(t, path); got != "" {
				t.Errorf("a cleared location left:\n%s", got)
			}
			if all := runTool(t, "exiftool", "-G1", "-a", "-s", path); !strings.Contains(all, c.kept) {
				t.Errorf("%s was removed as well", c.kept)
			}
		})
	}
}

// Clearing works on a file as ffmpeg wrote it, with no edit before.
func TestClearingAnFfmpegLocation(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("exiftool not installed")
	}
	for _, flags := range []string{"+faststart", "use_metadata_tags"} {
		path := filepath.Join(t.TempDir(), "a.mp4")
		runTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=d=1:s=64x64", "-pix_fmt", "yuv420p",
			"-metadata", "location=+41.4034-002.1740/", "-movflags", flags, path)
		if _, _, ok := readLocation(t, path); !ok {
			t.Fatal("the test file has no location")
		}
		if err := WriteLocation(path, ""); err != nil {
			t.Fatal(err)
		}
		if lat, lon, ok := readLocation(t, path); ok {
			t.Errorf("%s: the scanner still reads %v, %v", flags, lat, lon)
		}
	}
}
