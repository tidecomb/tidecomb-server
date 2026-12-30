package scan

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/audiocut"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/smartcut"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

var tagLine = regexp.MustCompile(`^\[(ItemList|iTunes|UserData|Keys|XMP-\S*)\] +(\S+) +: (.*)`)

// tagsOf are the values exiftool reads that describe the file, by group and name.
func tagsOf(t *testing.T, path string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, line := range strings.Split(runOutput(t, "exiftool", "-G1", "-a", "-s", "-n", path), "\n") {
		if m := tagLine.FindStringSubmatch(line); m != nil && m[2] != "ChapterList" {
			got[m[1]+":"+m[2]] = m[3]
		}
	}
	return got
}

// Every operation that writes a video or song again keeps what describes it
// (TC-0256).
func TestRewritesKeepTheMetadata(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"ffmpeg", "ffprobe", "exiftool", "kid3-cli"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	ctx := context.Background()
	for _, c := range []struct {
		name, file, result string
		cover              bool
		do                 func(t *testing.T, root, src, dst string) error
	}{
		{"cut", "a.mp4", "out.mp4", true, func(t *testing.T, _, src, dst string) error {
			return videocut.Write(ctx, src, dst, videocut.Range{Start: 2, End: 6})
		}},
		{"cut mov", "a.mov", "out.mov", false, func(t *testing.T, _, src, dst string) error {
			return videocut.Write(ctx, src, dst, videocut.Range{Start: 2, End: 6})
		}},
		{"smart cut", "a.mp4", "out.mp4", true, func(t *testing.T, _, src, dst string) error {
			_, err := smartcut.Write(ctx, src, dst, videocut.Range{Start: 1.5, End: 6.5}, testProfile(), smartcut.WriteOptions{})
			return err
		}},
		{"smart cut mov", "a.mov", "out.mov", false, func(t *testing.T, _, src, dst string) error {
			_, err := smartcut.Write(ctx, src, dst, videocut.Range{Start: 1.5, End: 6.5}, testProfile(), smartcut.WriteOptions{})
			return err
		}},
		{"repair", "a.mp4", "a.mp4", true, func(t *testing.T, root, src, _ string) error {
			mtest.Truncate(t, src, 12000)
			_, err := TrimTruncated(ctx, root, src)
			return err
		}},
		{"encode", "a.mp4", "a.mp4", false, encodeForTest},
		{"encode mov", "a.mov", "a.mp4", false, encodeForTest},
		{"convert", "a.mov", "a.mp4", false, func(t *testing.T, root, _, _ string) error {
			s, lib := testSetup(t)
			lib.Path = root
			if _, err := Scan(ctx, s, lib); err != nil {
				return err
			}
			out, err := ConvertMovFile(ctx, s, lib, oneFile(t, s).ID)
			if out.Status != "converted" {
				t.Fatalf("status %q: %s", out.Status, out.Reason)
			}
			return err
		}},
		{"cut song", "a.m4a", "out.m4a", true, func(t *testing.T, _, src, dst string) error {
			return audiocut.Write(ctx, src, dst, audiocut.Range{Start: 2, End: 6}, nil)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			src, dst := filepath.Join(root, c.file), filepath.Join(root, c.result)
			taggedClip(t, src, c.cover)
			want := tagsOf(t, src)
			if err := c.do(t, root, src, dst); err != nil {
				t.Fatal(err)
			}
			got := tagsOf(t, dst)
			if _, twice := got["UserData:Title"]; twice && got["ItemList:Title"] != "" {
				t.Error("the title is there twice")
			}
			if tech, err := mediainfo.Probe(dst); err != nil || !strings.HasPrefix(tech.Tags["com.apple.quicktime.location.iso6709"], "+41.4033") {
				t.Errorf("no exact location for the index: %v, %v", tech.Tags, err)
			}
			for k, v := range want {
				if c.file == "a.mov" && c.result == "a.mp4" && k == "UserData:Title" {
					k = "ItemList:Title" // where an MP4 has it
				}
				if got[k] != v {
					t.Errorf("%s = %q, was %q", k, got[k], v)
				}
			}
			if filepath.Ext(dst) != ".mov" { // the test's .mov has no tag box to edit
				four, title := 4, "New"
				if err := tagwrite.Write(dst, tagwrite.Fields{Rating: &four, Title: &title}); err != nil {
					t.Errorf("editing the result: %v", err)
				}
				if tech, err := mediainfo.Probe(dst); err != nil || tech.Tags["title"] != "New" {
					t.Errorf("the title reads %q after an edit (%v)", tech.Tags["title"], err)
				}
			}
			if in, err := mp4tags.Inspect(dst); err != nil || !in.Whole() {
				t.Errorf("the result is not whole: %+v, %v", in, err)
			}
			if out := runOutput(t, "ffmpeg", "-v", "error", "-i", dst, "-f", "null", "-"); out != "" {
				t.Errorf("the result does not decode: %s", out)
			}
			b, err := os.ReadFile(dst)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Index(string(b), "moov") > strings.Index(string(b), "mdat") {
				t.Error("moov is not first")
			}
		})
	}
}

func encodeForTest(t *testing.T, root, _, _ string) error {
	s, lib := testSetup(t)
	lib.Path = root
	ctx := context.Background()
	if _, err := Scan(ctx, s, lib); err != nil {
		return err
	}
	out, err := ApplyProfileFile(ctx, s, lib, oneFile(t, s).ID, testProfile(), false, "", ApplyProfileOptions{})
	if out.Status != "applied" {
		t.Fatalf("status %q: %s", out.Status, out.Reason)
	}
	return err
}

// taggedClip writes 8 seconds with a keyframe every second and metadata in every
// place a phone, a player or a tag editor puts it.
func taggedClip(t *testing.T, path string, cover bool) {
	t.Helper()
	ext := filepath.Ext(path)
	args := []string{"-v", "error"}
	if ext != ".m4a" {
		args = append(args, "-f", "lavfi", "-i", "testsrc=size=320x180:rate=10:duration=8")
	}
	args = append(args, "-f", "lavfi", "-i", "sine=duration=8", "-c:v", "libx264", "-g", "10", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-metadata", "title=Clip", "-metadata", "creation_time=2020-03-04T05:06:07Z", "-movflags", "+faststart", path)
	runOutput(t, "ffmpeg", args...)
	if ext != ".mov" { // kid3 writes none that has no tag box
		runOutput(t, "kid3-cli", "-c", "set rating 80", "-c", "set CATALOGNUMBER 'CN1'", "-c", "set 'Made With' 'x'", path)
	}
	if cover {
		jpg := filepath.Join(t.TempDir(), "cover.jpg")
		runOutput(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=64x64", "-frames:v", "1", jpg)
		runOutput(t, "kid3-cli", "-c", "set picture:'"+jpg+"' ''", path)
	}
	runOutput(t, "exiftool", "-q", "-overwrite_original", "-api", "QuickTimeHandler=1", "-ItemList:BeatsPerMinute=120",
		"-ItemList:Description=D", "-ItemList:SortName=S", "-UserData:Make=Cam", "-UserData:Model=M",
		"-Keys:Make=KCam", "-Keys:GPSCoordinates=41.403380, 2.174030", "-UserData:GPSCoordinates=41.403380, 2.174030",
		"-XMP-xmp:CreateDate=2020:03:04 05:06:07", path)
}
