package ffmpegcompat

import (
	"encoding/json"
	"math"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
)

// TestPhotoRotate rotates a JPEG and a HEIC through the API and asks the
// server's own renderers which way up each now is.
func TestPhotoRotate(t *testing.T) {
	requirePhotoTools(t)
	// The HEIC's source is turned already, which is what makes every encoder
	// write an irot property for it to change.
	sources := []photo{
		{name: "rotate-jpeg", w: 320, h: 240, orientation: 1, kind: "jpeg"},
		{name: "rotate-heic", w: 640, h: 480, orientation: 6, kind: "heic"},
	}
	made := map[string]photo{}
	api := newAPI(t, config.Library{Type: config.MediaTypePhoto}, func(dir string) {
		for _, p := range sources {
			if p.kind == "jpeg" {
				name, err := p.make(dir)
				if err != nil {
					t.Errorf("%s: %v", p.name, err)
					continue
				}
				made[name] = p
				continue
			}
			src, err := card(dir, ".src.jpg", p.w, p.h, "-q:v", "2")
			if err == nil {
				err = exif(src, "-Orientation#=6")
			}
			if err == nil {
				err = heic(src, dir+"/"+p.name+".heic", 8)
			}
			if err != nil {
				t.Logf("%s not made here: %v", p.name, err)
				continue
			}
			made[p.name+".heic"] = p
		}
	})
	// The orientations a right turn goes through, in order.
	cycle := []int{1, 6, 3, 8}
	for name, p := range made {
		t.Run(p.name, func(t *testing.T) {
			at := 0
			for cycle[at] != p.orientation {
				at++
			}
			id := api.id(name)
			for turn := 1; turn <= 4; turn++ {
				code, body := api.send(http.MethodPost, "/api/files/"+id+"/transform", map[string]any{"rotate": 90})
				if code != http.StatusOK {
					t.Fatalf("turn %d: %d %s", turn, code, body)
				}
				orientation := cycle[(at+turn)%4]
				for _, tier := range []string{"thumb?w=320", "full"} {
					code, _, img := api.get("/api/files/" + id + "/" + tier)
					if code != http.StatusOK {
						t.Fatalf("turn %d %s: %d %s", turn, tier, code, img)
					}
					// /full hands a JPEG over as it is, tag and all, which
					// ffmpeg applies here as a browser would.
					w, h, px, err := rawJPEG(t.TempDir(), img)
					if err != nil {
						t.Fatal(err)
					}
					if got, want := redCorner(px, w, h), orientCorner[orientation]; got != want {
						t.Errorf("turn %d %s: the red box is %s, want %s", turn, tier, got, want)
						continue
					}
					ref, err := expectedCard(p.w, p.h, orientation, w, h)
					if err != nil {
						t.Fatal(err)
					}
					if ps := framePSNR(px, ref); ps < 20 || math.IsNaN(ps) {
						t.Errorf("turn %d %s: %.1f dB from the card", turn, tier, ps)
					}
				}
			}
		})
	}
}

// TestVideoRotate turns videos that start each way up, through the API, and
// asks ffmpeg (as a player would) and the server's renderers which way up they
// now are. Half carry a cover, which is remuxed; half are written in place.
func TestVideoRotate(t *testing.T) {
	requireFFmpeg(t)
	requirePhotoTools(t)
	const w, h = 640, 480
	cycle := []int{1, 6, 3, 8} // EXIF's names for 0, 90, 180, 270 clockwise
	type source struct {
		start  int
		cover  bool
		frames string // the coded pictures, before any turn
	}
	coded := func(path string) string {
		out, err := runTool(false, "ffmpeg", "-nostdin", "-v", "error", "-noautorotate", "-i", path,
			"-map", "0:V:0", "-f", "framemd5", "-")
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	made := map[string]source{}
	api := newAPI(t, config.Library{Type: config.MediaTypeVideo}, func(dir string) {
		scratch := t.TempDir()
		img, err := card(scratch, "card.png", w, h)
		if err != nil {
			t.Fatal(err)
		}
		flat := filepath.Join(scratch, "flat.mp4")
		if o, err := ffmpeg("-v", "error", "-y", "-loop", "1", "-i", img, "-t", "1", "-r", "10",
			"-c:v", "libx264", "-crf", "12", "-pix_fmt", "yuv420p", flat); err != nil {
			t.Fatalf("%v: %s", err, o)
		}
		for start, degrees := range []string{"0", "-90", "180", "90"} { // ffmpeg's are counter-clockwise
			for _, cover := range []bool{false, true} {
				name := "from" + []string{"0", "90", "180", "270"}[start]
				args := []string{"-v", "error", "-y", "-display_rotation", degrees, "-i", flat}
				if cover {
					name += "-cover"
					still, err := card(scratch, name+".jpg", w, h, "-q:v", "2")
					if err == nil && start > 0 {
						// The cover is what the video looks like when shown.
						shown := filepath.Join(scratch, name+"-shown.jpg")
						var o string
						if o, err = ffmpeg("-v", "error", "-y", "-i", still, "-vf", orientFilter[cycle[start]], "-q:v", "2", shown); err != nil {
							t.Fatalf("%v: %s", err, o)
						}
						still = shown
					}
					if err != nil {
						t.Fatal(err)
					}
					args = append(args, "-i", still, "-map", "0", "-map", "1", "-disposition:v:1", "attached_pic")
				}
				out := filepath.Join(dir, name+".mp4")
				if o, err := ffmpeg(append(args, "-c", "copy", out)...); err != nil {
					t.Fatalf("%v: %s", err, o)
				}
				made[name+".mp4"] = source{start: start, cover: cover, frames: coded(out)}
			}
		}
	})
	for name, src := range made {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			id, abs := api.id(name), filepath.Join(api.lib.Path, name)
			check := func(what string, at int, img []byte) {
				t.Helper()
				gw, gh, px, err := rawJPEG(t.TempDir(), img)
				if err != nil {
					t.Fatal(err)
				}
				if got, want := redCorner(px, gw, gh), orientCorner[cycle[at]]; got != want {
					t.Errorf("%s: the red box is %s, want %s", what, got, want)
					return
				}
				ref, err := expectedCard(w, h, cycle[at], gw, gh)
				if err != nil {
					t.Fatal(err)
				}
				if ps := framePSNR(px, ref); ps < 20 || math.IsNaN(ps) {
					t.Errorf("%s: %.1f dB from the card", what, ps)
				}
			}
			at := src.start
			for _, turn := range []struct{ degrees, quarters int }{{90, 1}, {-90, 3}, {180, 2}, {90, 1}, {90, 1}} {
				code, body := api.send(http.MethodPost, "/api/files/"+id+"/transform", map[string]any{"rotate": turn.degrees})
				if code != http.StatusOK {
					t.Fatalf("%d %s", code, body)
				}
				var r struct{ Notes []string }
				if err := json.Unmarshal(body, &r); err != nil || len(r.Notes) != 0 {
					t.Errorf("notes %v, %v", r.Notes, err)
				}
				at = (at + turn.quarters) % 4
				frame, err := runTool(false, "ffmpeg", "-nostdin", "-v", "error", "-i", abs, "-map", "0:V:0",
					"-frames:v", "1", "-q:v", "2", "-c:v", "mjpeg", "-f", "image2pipe", "-")
				if err != nil {
					t.Fatal(err)
				}
				check("the video", at, frame)
				code, _, thumb := api.get("/api/files/" + id + "/thumb?w=320")
				if code != http.StatusOK {
					t.Fatalf("thumb: %d %s", code, thumb)
				}
				check("the thumbnail", at, thumb)
			}
			if got := coded(abs); got != src.frames {
				t.Error("the coded pictures changed")
			}
		})
	}
}
