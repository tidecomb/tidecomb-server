package tagnormalize

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", name, err, out)
	}
	return string(out)
}

var tagLine = regexp.MustCompile(`^\[(ItemList|iTunes|UserData|Keys|XMP-\S*)\] +(\S+) +: (.*)`)

// tags are the values exiftool reads, by group and name.
func tags(t *testing.T, path string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, line := range strings.Split(run(t, "exiftool", "-G1", "-a", "-s", "-n", path), "\n") {
		if m := tagLine.FindStringSubmatch(line); m != nil && m[2] != "ChapterList" {
			got[m[1]+":"+m[2]] = m[3]
		}
	}
	return got
}

func media(t *testing.T, path string) string {
	t.Helper()
	return run(t, "ffmpeg", "-v", "error", "-i", path, "-map", "0:v:0", "-map", "0:a:0", "-c", "copy", "-f", "framemd5", "-") +
		run(t, "ffmpeg", "-v", "error", "-i", path, "-map", "0:v:0", "-map", "0:a:0", "-f", "framemd5", "-")
}

func trackCount(t *testing.T, path string) int {
	t.Helper()
	return len(strings.Fields(run(t, "ffprobe", "-v", "error", "-show_entries", "stream=index", "-of", "csv=p=0", path)))
}

func tools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe", "exiftool", "kid3-cli"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
}

func clip(t *testing.T, path string, args ...string) {
	t.Helper()
	run(t, "ffmpeg", append(append([]string{"-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x180:rate=10:duration=2", "-f", "lavfi", "-i", "sine=duration=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest"}, args...), path)...)
}

// moved is where each key of the test file ends up.
var moved = map[string][2]string{ // key: value, then the tag that has it
	"title":                      {"T", "ItemList:Title"},
	"artist":                     {"A", "ItemList:Artist"},
	"album_artist":               {"AA", "ItemList:AlbumArtist"},
	"composer":                   {"C", "ItemList:Composer"},
	"album":                      {"AL", "ItemList:Album"},
	"date":                       {"2021", "ItemList:ContentCreateDate"},
	"encoding_tool":              {"ET", "ItemList:Encoder"},
	"comment":                    {"CM", "ItemList:Comment"},
	"genre":                      {"G", "ItemList:Genre"},
	"copyright":                  {"CP", "ItemList:Copyright"},
	"grouping":                   {"GR", "ItemList:Grouping"},
	"lyrics":                     {"L", "ItemList:Lyrics"},
	"description":                {"D", "ItemList:Description"},
	"synopsis":                   {"SY", "ItemList:LongDescription"},
	"show":                       {"SH", "ItemList:TVShow"},
	"episode_id":                 {"E1", "ItemList:TVEpisodeID"},
	"network":                    {"N", "ItemList:TVNetworkName"},
	"keywords":                   {"k1,k2", "ItemList:Keyword"},
	"episode_sort":               {"4", "ItemList:TVEpisode"},
	"season_number":              {"5", "ItemList:TVSeason"},
	"media_type":                 {"6", "ItemList:MediaType"},
	"hd_video":                   {"1", "ItemList:HDVideo"},
	"gapless_playback":           {"1", "ItemList:PlayGap"},
	"compilation":                {"1", "ItemList:Compilation"},
	"track":                      {"3/12", "ItemList:TrackNumber"},
	"disc":                       {"one", "Keys:Disc"}, // not a number
	"tmpo":                       {"120", "ItemList:BeatsPerMinute"},
	"catalog_number":             {"CN1", "Keys:CatalogNumber"},
	"make":                       {"Cam", "Keys:Make"},
	"com.apple.quicktime.model":  {"Mod", "Keys:Model"},
	"com.example.something.else": {"x", "Keys:ExampleSomethingElse"},
}

// A file with QuickTime keys keeps every one of them, its other metadata and
// all its tracks, and can be edited.
func TestNormalizeLosesNothing(t *testing.T) {
	t.Parallel()
	tools(t)
	for _, name := range []string{"back.mp4", "front.mp4", "a.mov"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), name)
			chapters := filepath.Join(t.TempDir(), "ch.txt")
			writeFile(t, chapters, ";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1\nSTART=0\nEND=1\ntitle=One\n[CHAPTER]\nTIMEBASE=1/1\nSTART=1\nEND=2\ntitle=Two\n")
			base := filepath.Join(t.TempDir(), "base.mp4")
			clip(t, base)
			args := []string{"-v", "error", "-i", base, "-i", chapters, "-map", "0", "-map_chapters", "1", "-c", "copy",
				"-metadata", "location=+41.4034-002.1740/"}
			for k, v := range moved {
				args = append(args, "-metadata", k+"="+v[0])
			}
			flags := "use_metadata_tags"
			if name == "front.mp4" {
				flags += "+faststart"
			}
			run(t, "ffmpeg", append(args, "-movflags", flags, path)...)
			run(t, "exiftool", "-q", "-overwrite_original", "-XMP-dc:Source=S", "-UserData:Model=UM", path)

			before, wantMedia, tracks := tags(t, path), media(t, path), trackCount(t, path)
			if f, err := mp4tags.MetaFormat(path); err != nil || f != mp4tags.FormatKeys {
				t.Fatalf("format = %v (err %v), want keys", f, err)
			}
			if changed, err := Normalize(path); err != nil || !changed {
				t.Fatalf("Normalize = %v, %v", changed, err)
			}
			check := func(step string) {
				t.Helper()
				got := tags(t, path)
				for k, want := range moved {
					v := want[0]
					if k == "track" {
						v = "3 of 12"
					}
					if got[want[1]] != v {
						t.Errorf("%s: %s = %q in %s, want %q", step, k, got[want[1]], want[1], v)
					}
				}
				for k, v := range before {
					if !strings.HasPrefix(k, "Keys:") && got[k] != v {
						t.Errorf("%s: %s = %q, was %q", step, k, got[k], v)
					}
				}
				if p := got["Keys:GPSCoordinates"]; !strings.HasPrefix(p, "41.4034 -2.174") {
					t.Errorf("%s: location = %q", step, p)
				}
				if media(t, path) != wantMedia {
					t.Errorf("%s: the picture or sound changed", step)
				}
				if n := trackCount(t, path); n != tracks {
					t.Errorf("%s: %d tracks, had %d", step, n, tracks)
				}
				if n := strings.Count(run(t, "ffprobe", "-v", "error", "-show_chapters", "-of", "csv", path), "chapter,"); n != 2 {
					t.Errorf("%s: %d chapters, want 2", step, n)
				}
			}
			check("normalizing")
			if f, err := mp4tags.MetaFormat(path); err != nil || f != mp4tags.FormatITunes {
				t.Errorf("format = %v (err %v), want itunes", f, err)
			}
			four := 4
			if err := tagwrite.Write(path, tagwrite.Fields{Rating: &four}); err != nil {
				t.Fatalf("editing the normalized file: %v", err)
			}
			check("rating")
		})
	}
}

// The two remedies that need a new container keep what was in the old one.
func TestRelayKeepsTheMetadata(t *testing.T) {
	t.Parallel()
	tools(t)
	extra := []string{"-q", "-overwrite_original", "-api", "QuickTimeHandler=1", "-UserData:Make=Cam", "-Keys:Model=KM",
		"-Keys:GPSCoordinates=41.403380, 2.174030", "-XMP-dc:Source=S"}
	for _, c := range []struct {
		name  string
		remux func(string) (bool, error)
	}{{"itunes.mp4", Canonicalize}, {"bare.mov", Recreate}, {"bare.mp4", Recreate}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), c.name)
			if c.name == "itunes.mp4" {
				clip(t, path, "-metadata", "title=T")
				run(t, "kid3-cli", "-c", "set rating 80", "-c", "set CATALOGNUMBER 'CN1'", path)
				run(t, "exiftool", append(slices.Clone(extra), "-ItemList:SortName=S", path)...)
			} else {
				clip(t, path, "-map_metadata", "-1", "-fflags", "+bitexact")
				if c.name == "bare.mp4" { // ffmpeg writes a tag box there
					run(t, "exiftool", "-q", "-overwrite_original", "-ItemList:all=", path)
				}
				run(t, "exiftool", append(slices.Clone(extra), path)...)
			}
			before, want := tags(t, path), media(t, path)
			changed, err := c.remux(path)
			if err != nil {
				t.Fatal(err)
			}
			if !changed {
				t.Skip("the test file has a tag box")
			}
			got := tags(t, path)
			for k, v := range before {
				if got[k] != v {
					t.Errorf("%s = %q, was %q", k, got[k], v)
				}
			}
			if media(t, path) != want {
				t.Error("the picture or sound changed")
			}
			if f, err := mp4tags.MetaFormat(path); err != nil || f != mp4tags.FormatITunes {
				t.Errorf("format = %v (err %v), want itunes", f, err)
			}
			four := 4
			if err := tagwrite.Write(path, tagwrite.Fields{Rating: &four}); err != nil {
				t.Errorf("editing the new file: %v", err)
			}
		})
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
