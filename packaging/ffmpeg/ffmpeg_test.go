package ffmpeg

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
)

const root = "../../"

func definition(t *testing.T) map[string]string {
	t.Helper()
	def, err := Definition()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"FFMPEG_VERSION", "FFMPEG_URL", "FFMPEG_SHA256", "FFMPEG_BASE", "FFMPEG_LIBS", "FFMPEG_LINUX", "FFMPEG_WINDOWS"} {
		if def[name] == "" {
			t.Fatalf("ffmpeg.conf sets no %s", name)
		}
	}
	return def
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(root + path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type component struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Sources []struct {
		URL    string `json:"url"`
		SHA256 string `json:"sha256"`
	} `json:"sources"`
	DefinedIn string `json:"defined_in"`
}

func ffmpegComponent(t *testing.T, path, name string) component {
	t.Helper()
	var manifest struct {
		Components []component `json:"components"`
	}
	if err := json.Unmarshal([]byte(read(t, path)), &manifest); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	for _, c := range manifest.Components {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("%s has no component %s", path, name)
	return component{}
}

// The macOS pins cannot read ffmpeg.conf, so they repeat it.
func TestMacOSPinIsTheDefinition(t *testing.T) {
	def := definition(t)
	c := ffmpegComponent(t, "packaging/macos/pins.json", "ffmpeg")
	if c.Version != def["FFMPEG_VERSION"] {
		t.Errorf("packaging/macos/pins.json has ffmpeg %s, ffmpeg.conf has %s", c.Version, def["FFMPEG_VERSION"])
	}
	if len(c.Sources) != 1 {
		t.Fatalf("packaging/macos/pins.json gives ffmpeg %d sources, want 1", len(c.Sources))
	}
	if c.Sources[0].URL != def["FFMPEG_URL"] {
		t.Errorf("packaging/macos/pins.json takes ffmpeg from %s, ffmpeg.conf from %s", c.Sources[0].URL, def["FFMPEG_URL"])
	}
	if c.Sources[0].SHA256 != def["FFMPEG_SHA256"] {
		t.Errorf("packaging/macos/pins.json's ffmpeg source has SHA-256 %s, ffmpeg.conf has %s", c.Sources[0].SHA256, def["FFMPEG_SHA256"])
	}
}

// The Linux and Windows builds read ffmpeg.conf, and must not grow a copy of
// their own beside it: a version, a checksum or a feature.
func TestBuildsReadTheDefinition(t *testing.T) {
	def := definition(t)
	copied := regexp.MustCompile(`(?m)^[^#\n]*(FFMPEG_(VERSION|VER|SHA256|SHA|URL)=|releases/ffmpeg-|` +
		regexp.QuoteMeta(def["FFMPEG_SHA256"]) + `|--disable-autodetect\b|--enable-(gpl|version3|zlib|bzlib|lzma|iconv|pthreads|w32threads|libvmaf|libx26[45]|libdav1d|libvpx|libmp3lame|libvorbis|libopus)\b).*$`)
	for _, path := range []string{
		"Dockerfile",
		"packaging/windows/ffmpeg/build.sh",
		"packaging/windows/fetch-tools.sh",
		"scripts/image-sources/collect.sh",
	} {
		text := read(t, path)
		if !strings.Contains(text, "ffmpeg.conf") {
			t.Errorf("%s does not read packaging/ffmpeg/ffmpeg.conf", path)
		}
		for _, line := range copied.FindAllString(text, -1) {
			t.Errorf("%s repeats what belongs in ffmpeg.conf: %s", path, strings.TrimSpace(line))
		}
	}
	// sources.py fills this entry from the definition.
	c := ffmpegComponent(t, "packaging/windows/sources.json", "FFmpeg")
	if c.DefinedIn != "packaging/ffmpeg/ffmpeg.conf" || c.Version != "" || len(c.Sources) != 0 {
		t.Errorf("packaging/windows/sources.json: FFmpeg must be defined_in packaging/ffmpeg/ffmpeg.conf, with no version or sources of its own: %+v", c)
	}
}

// What people read names the version too.
func TestDocumentsNameTheVersion(t *testing.T) {
	def := definition(t)
	for path, pattern := range map[string]string{
		"packaging/windows/NOTICE.txt":  `(?m)^ffmpeg, ffprobe +(\S+)`,
		"docs/user/deploy-container.md": `\[ffmpeg-([\d.]+)\.tar\.xz\]`,
	} {
		t.Run(path, func(t *testing.T) {
			// The image's build context, where the suite also runs, leaves docs/ out.
			if _, err := os.Stat(root + "docs"); errors.Is(err, fs.ErrNotExist) && strings.HasPrefix(path, "docs/") {
				t.Skip("no docs/ here")
			}
			m := regexp.MustCompile(pattern).FindStringSubmatch(read(t, path))
			if m == nil {
				t.Fatalf("%s: nothing matches %s", path, pattern)
			}
			if m[1] != def["FFMPEG_VERSION"] {
				t.Errorf("%s names ffmpeg %s, ffmpeg.conf has %s", path, m[1], def["FFMPEG_VERSION"])
			}
		})
	}
	t.Run("source link", func(t *testing.T) {
		if _, err := os.Stat(root + "docs"); errors.Is(err, fs.ErrNotExist) {
			t.Skip("no docs/ here")
		}
		if !strings.Contains(read(t, "docs/user/deploy-container.md"), "("+def["FFMPEG_URL"]+")") {
			t.Errorf("docs/user/deploy-container.md does not link %s", def["FFMPEG_URL"])
		}
	})
}

func TestDifferences(t *testing.T) {
	def := definition(t)
	ours := func(version, platform string) string {
		return "ffmpeg version " + version + " Copyright (c) the FFmpeg developers\nbuilt with gcc\nconfiguration: --prefix=/x " +
			def["FFMPEG_BASE"] + " " + def["FFMPEG_LIBS"] + " " + platform + "\nlibavutil 1\n"
	}
	for _, c := range []struct {
		name, out, goos string
		want            []string
	}{
		{"ours", ours(def["FFMPEG_VERSION"], def["FFMPEG_LINUX"]), "linux", nil},
		{"another version", ours("8.0.1-3ubuntu2", def["FFMPEG_LINUX"]), "linux", []string{"version 8.0.1-3ubuntu2, we ship " + def["FFMPEG_VERSION"]}},
		{"a library missing", strings.Replace(ours(def["FFMPEG_VERSION"], def["FFMPEG_LINUX"]), "--enable-libdav1d ", "", 1), "linux", []string{"without --enable-libdav1d"}},
		{"another platform's build", ours(def["FFMPEG_VERSION"], def["FFMPEG_WINDOWS"]), "linux", []string{"without --enable-shared --disable-static --enable-pthreads"}},
		{"no list for the platform", "ffmpeg version " + def["FFMPEG_VERSION"] + " Copyright\nconfiguration: --enable-gpl\n", "darwin", nil},
		{"no output", "", "darwin", []string{"we ship"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := Differences(c.out, c.goos)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(c.want) {
				t.Fatalf("got %q, want %q", got, c.want)
			}
			for i := range got {
				if !strings.Contains(got[i], c.want[i]) {
					t.Errorf("got %q, want it to contain %q", got[i], c.want[i])
				}
			}
		})
	}
}
