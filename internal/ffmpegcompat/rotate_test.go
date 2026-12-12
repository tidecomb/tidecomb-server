package ffmpegcompat

import (
	"math"
	"net/http"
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
