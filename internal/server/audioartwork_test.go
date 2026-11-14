package server

import (
	"bytes"
	"context"
	"image"
	_ "image/jpeg"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// synthAudioWithArt writes a 2 s sine tone to dir/name. With art > 0 it also
// embeds a art x art picture as an attached_pic stream, the way a tagger
// does (mp3: ID3 APIC, m4a: covr), so ffprobe reports it as a real embedded
// cover would. Synthetic only; never a real library file.
func synthAudioWithArt(t *testing.T, dir, name string, art int) {
	t.Helper()
	out := filepath.Join(dir, name)
	args := []string{"-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=2"}
	if art > 0 {
		args = append(args, "-f", "lavfi", "-i", "testsrc=s="+strconv.Itoa(art)+"x"+strconv.Itoa(art),
			"-frames:v", "1", "-map", "0:a", "-map", "1:v", "-c:v", "mjpeg",
			"-disposition:v", "attached_pic")
	}
	args = append(args, "-y", out)
	if o, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Skipf("synthesizing %s: %v: %s", name, err, o)
	}
}

// TestAudioThumbEmbeddedArtwork: an audio file with an embedded picture is
// served that picture at every allowed width, fitted inside the width and
// never upscaled; a file without one is a plain 404. TC-0187.
func TestAudioThumbEmbeddedArtwork(t *testing.T) {
	requireFFmpeg(t)
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()
	lib := config.Library{ID: "tracks", Name: "Tracks", Path: libPath, Type: config.MediaTypeAudio}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	handler, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })

	cases := []struct {
		name string
		art  int // source picture edge, 0 = none
	}{
		{"big.mp3", 1200},
		{"big.m4a", 1200},
		{"small.mp3", 100},
		{"none.mp3", 0},
		{"none.m4a", 0},
	}
	ids := map[string]string{}
	got, err := s.GetLibrary(ctx, "tracks")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		synthAudioWithArt(t, libPath, c.name, c.art)
		f := db.File{ID: db.NewID(), Library: "tracks", Path: c.name, Type: "audio", LastSeen: 1}
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
		if _, _, err := scan.RefreshFile(ctx, s, *got, f.ID); err != nil {
			t.Fatalf("extracting %s: %v", c.name, err)
		}
		ids[c.name] = f.ID
	}

	for _, c := range cases {
		for _, w := range []int{0, 160, 320, 480, 640} {
			url := "/api/files/" + ids[c.name] + "/thumb"
			if w > 0 {
				url += "?w=" + strconv.Itoa(w)
			}
			rec := adminReq(t, handler, "GET", url, "")
			if c.art == 0 {
				if rec.Code != http.StatusNotFound {
					t.Errorf("%s w=%d: %d, want 404 (no art)", c.name, w, rec.Code)
				}
				continue
			}
			if rec.Code != http.StatusOK {
				t.Errorf("%s w=%d: %d %s, want 200", c.name, w, rec.Code, rec.Body)
				continue
			}
			cfg, format, err := image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
			if err != nil || format != "jpeg" {
				t.Errorf("%s w=%d: not a JPEG (%v, %q)", c.name, w, err, format)
				continue
			}
			tier := w
			if tier == 0 {
				tier = 640
			}
			want := min(tier, c.art)
			if cfg.Width != want || cfg.Height != want {
				t.Errorf("%s w=%d: %dx%d, want %dx%d (fit inside the tier, never upscale)",
					c.name, w, cfg.Width, cfg.Height, want, want)
			}
		}
	}
}

// TestAudioWithoutCoverNeverRenders: a scanned audio record that says it has
// no cover is answered 404 without a render attempt, so a first view over
// thousands of art-less tracks costs no ffmpeg runs and no render-gate slots.
// Proved by lying: the file on disk carries art, the record (as scanned)
// does not, and the record wins. A record not yet scanned is still tried.
func TestAudioWithoutCoverNeverRenders(t *testing.T) {
	requireFFmpeg(t)
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()
	lib := config.Library{ID: "tracks", Name: "Tracks", Path: libPath, Type: config.MediaTypeAudio}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	handler, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })

	synthAudioWithArt(t, libPath, "a.mp3", 300)
	synthAudioWithArt(t, libPath, "p.mp3", 300)
	scanned := db.File{ID: db.NewID(), Library: "tracks", Path: "a.mp3", Type: "audio", LastSeen: 1,
		Audio: &db.AudioMeta{Duration: 2}} // scanned, HasCover false
	pending := db.File{ID: db.NewID(), Library: "tracks", Path: "p.mp3", Type: "audio", LastSeen: 1}
	for _, f := range []db.File{scanned, pending} {
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	if rec := adminReq(t, handler, "GET", "/api/files/"+scanned.ID+"/thumb?w=160", ""); rec.Code != http.StatusNotFound {
		t.Errorf("scanned, no cover: %d, want 404 without a render", rec.Code)
	}
	if rec := adminReq(t, handler, "GET", "/api/files/"+pending.ID+"/thumb?w=160", ""); rec.Code != http.StatusOK {
		t.Errorf("pending (unscanned): %d, want it tried and served", rec.Code)
	}
}
