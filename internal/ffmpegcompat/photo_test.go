package ffmpegcompat

import (
	"crypto/sha256"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/photoconvert"
	"github.com/tidecomb/tidecomb-server/internal/photometa"
	"github.com/tidecomb/tidecomb-server/internal/photowrite"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// The photo fixtures are the same test card as the videos' (colour bars, a red
// box in the top-left corner), written as JPEG, PNG and HEIC, with the EXIF
// orientation set on purpose. The pixels are stored unrotated; the tag says how
// they are shown, so a thumbnail that ignores it is the wrong way up.

func requirePhotoTools(t *testing.T) {
	t.Helper()
	requireFFmpeg(t)
	if _, err := exec.LookPath("exiftool"); err != nil {
		t.Skip("exiftool not installed")
	}
}

// orient: where the red box lands for each EXIF orientation, and whether the
// shown picture is portrait.
var orientCorner = map[int]string{1: "top-left", 3: "bottom-right", 6: "top-right", 8: "bottom-left"}

// orientFilter turns the card as a viewer shows it for an EXIF orientation.
var orientFilter = map[int]string{1: "null", 3: "transpose=2,transpose=2", 6: "transpose=1", 8: "transpose=2"}

// card writes the test card as an image of the given type and size.
func card(dir, name string, w, h int, extra ...string) (string, error) {
	path := filepath.Join(dir, name)
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", fmt.Sprintf("smptebars=size=%dx%d:rate=1:duration=1", w, h),
		"-vf", "drawbox=x=0:y=0:w=iw/3:h=ih/3:color=red:t=fill", "-frames:v", "1"}
	args = append(args, extra...)
	args = append(args, path)
	if o, err := ffmpeg(args...); err != nil {
		return "", fmt.Errorf("%v: %s", err, o)
	}
	return path, nil
}

// exif runs exiftool on a file, in place.
func exif(path string, args ...string) error {
	out, err := exec.Command("exiftool", append([]string{"-overwrite_original", "-q", "-q"}, append(args, path)...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("exiftool: %v: %s", err, out)
	}
	return nil
}

// heic writes a HEIC of the card with whichever encoder this machine has, in the
// order heif-enc, vips, sips. An error says none could.
func heic(src, dst string, bits int) error {
	var errs []string
	if p, err := exec.LookPath("heif-enc"); err == nil {
		args := []string{"-q", "85", "-o", dst, src}
		if bits > 8 {
			args = append([]string{"-b", strconv.Itoa(bits)}, args...)
		}
		if out, err := exec.Command(p, args...).CombinedOutput(); err == nil {
			return nil
		} else {
			errs = append(errs, "heif-enc: "+strings.TrimSpace(string(out)))
		}
	}
	if bits == 0 || bits == 8 {
		if p, err := exec.LookPath("vips"); err == nil {
			if out, err := exec.Command(p, "heifsave", src, dst, "--Q", "85").CombinedOutput(); err == nil {
				return nil
			} else {
				errs = append(errs, "vips: "+strings.TrimSpace(string(out)))
			}
		}
		if p, err := exec.LookPath("sips"); err == nil {
			if out, err := exec.Command(p, "-s", "format", "heic", src, "--out", dst).CombinedOutput(); err == nil {
				return nil
			} else {
				errs = append(errs, "sips: "+strings.TrimSpace(string(out)))
			}
		}
	}
	return fmt.Errorf("no HEIC encoder worked here: %s", strings.Join(errs, "; "))
}

// expectedCard is the card at the size and orientation a viewer shows it,
// scaled to w x h, as raw 4:2:0 pixels.
func expectedCard(cw, ch, orientation, w, h int) ([]byte, error) {
	vf := fmt.Sprintf("drawbox=x=0:y=0:w=iw/3:h=ih/3:color=red:t=fill,%s,scale=%d:%d:flags=bicubic", orientFilter[orientation], w, h)
	out, err := runTool(false, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", fmt.Sprintf("smptebars=size=%dx%d:rate=1:duration=1", cw, ch),
		"-vf", vf, "-frames:v", "1", "-pix_fmt", "yuv420p", "-f", "rawvideo", "-")
	if err != nil || len(out) == 0 {
		return nil, fmt.Errorf("expected card: %v", err)
	}
	return out, nil
}

type photo struct {
	name        string
	w, h        int
	orientation int    // EXIF orientation (1 when unset)
	kind        string // jpeg, png, heic
	bits        int    // HEIC bit depth, 8 when 0
	// upscales: a known gap on macOS, where HEIC is rendered by sips: the server
	// stretches this photo to the requested thumbnail size when it is smaller (a
	// JPEG is left at its own size, and so is a HEIC rendered by libheif).
	upscales bool
}

var photos = []photo{
	{name: "jpeg-plain", w: 320, h: 240, orientation: 1, kind: "jpeg"},
	{name: "jpeg-o3", w: 320, h: 240, orientation: 3, kind: "jpeg"},
	{name: "jpeg-o6", w: 320, h: 240, orientation: 6, kind: "jpeg"},
	{name: "jpeg-o8", w: 320, h: 240, orientation: 8, kind: "jpeg"},
	{name: "jpeg-large", w: 4000, h: 3000, orientation: 1, kind: "jpeg"},
	{name: "jpeg-large-o6", w: 4000, h: 3000, orientation: 6, kind: "jpeg"},
	{name: "png", w: 320, h: 240, orientation: 1, kind: "png"},
	{name: "png-o3", w: 320, h: 240, orientation: 3, kind: "png"},
	{name: "png-o6", w: 320, h: 240, orientation: 6, kind: "png"},
	{name: "png-o8", w: 320, h: 240, orientation: 8, kind: "png"},
	{name: "png-large-o6", w: 4000, h: 3000, orientation: 6, kind: "png"},
	{name: "heic-plain", w: 320, h: 240, orientation: 1, kind: "heic", upscales: true},
	{name: "heic-large", w: 4000, h: 3000, orientation: 1, kind: "heic"},
	{name: "heic-10bit", w: 320, h: 240, orientation: 1, kind: "heic", bits: 10, upscales: true},
}

// make writes the photo into dir and returns its file name, or an error saying
// why it could not be made here.
func (p photo) make(dir string) (string, error) {
	switch p.kind {
	case "png":
		path, err := card(dir, p.name+".png", p.w, p.h)
		if err == nil && p.orientation != 1 {
			err = exif(path, "-Orientation#="+strconv.Itoa(p.orientation))
		}
		return p.name + ".png", err
	case "heic":
		jpg, err := card(dir, ".src-"+p.name+".jpg", p.w, p.h, "-q:v", "2")
		if err != nil {
			return "", err
		}
		defer os.Remove(jpg)
		return p.name + ".heic", heic(jpg, filepath.Join(dir, p.name+".heic"), p.bits)
	}
	path, err := card(dir, p.name+".jpg", p.w, p.h, "-q:v", "2")
	if err != nil {
		return "", err
	}
	if p.orientation != 1 {
		if err := exif(path, "-Orientation#="+strconv.Itoa(p.orientation)); err != nil {
			return "", err
		}
	}
	return p.name + ".jpg", nil
}

func (a *api) record(rel string) db.File {
	a.t.Helper()
	files, err := a.store.SearchFiles(contextBG(), "", nil, "", 0, 0)
	if err != nil {
		a.t.Fatal(err)
	}
	for _, f := range files {
		if f.Path == rel {
			return f
		}
	}
	a.t.Fatalf("%s is not in the index", rel)
	return db.File{}
}

// TestPhotoThumbnails asks the real server for each photo's thumbnail and view
// at every tier: a JPEG, no larger than asked, the right way up for its EXIF
// orientation, the card's own picture.
func TestPhotoThumbnails(t *testing.T) {
	requirePhotoTools(t)
	made := map[string]photo{}
	skipped := map[string]string{}
	api := newAPI(t, config.Library{Type: config.MediaTypePhoto}, func(dir string) {
		for _, p := range photos {
			name, err := p.make(dir)
			if err != nil {
				skipped[p.name] = err.Error()
				continue
			}
			made[name] = p
		}
	})
	for _, p := range photos {
		if why, ok := skipped[p.name]; ok {
			record("photo-thumb "+p.name, map[string]any{"kind": "photo-thumb", "source": p.name, "outcome": "not made on this machine"})
			t.Logf("%s not made here: %s", p.name, why)
		}
	}
	for name, p := range made {
		name, p := name, p
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			id := api.id(name)
			shownW, shownH := p.w, p.h
			if p.orientation == 6 || p.orientation == 8 {
				shownW, shownH = p.h, p.w
			}
			gapSeen := false
			defer func() {
				if p.upscales && runtime.GOOS == "darwin" && !gapSeen {
					t.Errorf("%s is pinned as stretched to the requested size, but is not: unpin it", p.name)
				}
			}()
			tiers := []string{"thumb?w=160", "thumb?w=640"}
			if p.w >= 3000 {
				tiers = append(tiers, "view?w=2048", "view?w=2560")
			}
			for _, tier := range tiers {
				edge, _ := strconv.Atoi(tier[strings.Index(tier, "=")+1:])
				key := fmt.Sprintf("photo %s %s", p.name, tier)
				rec := map[string]any{"kind": "photo-thumb", "source": p.name, "tier": tier}
				code, ct, body := api.get("/api/files/" + id + "/" + tier)
				rec["status"] = code
				if code != 200 || !strings.Contains(ct, "jpeg") {
					record(key, rec)
					t.Errorf("%s: status %d, type %q", tier, code, ct)
					continue
				}
				w, h, px, err := rawJPEG(t.TempDir(), body)
				if err != nil {
					record(key, rec)
					t.Errorf("%s: %v", tier, err)
					continue
				}
				rec["width"], rec["height"] = w, h
				long := max(w, h)
				srcLong := max(shownW, shownH)
				if long > edge {
					t.Errorf("%s: %dx%d is over the requested edge", tier, w, h)
				}
				if want := min(edge, srcLong); long != want && srcLong >= 160 {
					if p.upscales && runtime.GOOS == "darwin" && long > srcLong {
						t.Logf("known gap: %s is stretched to %d from %d", tier, long, srcLong)
						gapSeen = true
					} else {
						t.Errorf("%s: long edge is %d, want %d", tier, long, want)
					}
				}
				if (h > w) != (shownH > shownW) {
					t.Errorf("%s: %dx%d, but the photo is shown %dx%d", tier, w, h, shownW, shownH)
				}
				if math.Abs(float64(w)/float64(h)/(float64(shownW)/float64(shownH))-1) > 0.03 {
					t.Errorf("%s: %dx%d is the wrong shape for a %dx%d photo", tier, w, h, shownW, shownH)
				}
				ref, err := expectedCard(p.w, p.h, p.orientation, w, h)
				if err != nil {
					t.Error(err)
					continue
				}
				got, want := redCorner(px, w, h), orientCorner[p.orientation]
				rec["red_corner"] = got
				if got != want {
					t.Errorf("%s: the red box is %s, want %s: the photo is the wrong way up for orientation %d", tier, got, want, p.orientation)
				}
				ps := framePSNR(px, ref)
				floor := 20.0
				if p.bits > 8 {
					floor = 15 // tone mapping of 10-bit is the server's choice
				}
				rec["picture_ok"] = ps >= floor
				record(key, rec)
				if ps < floor {
					t.Errorf("%s: %.1f dB from the card (floor %.0f)", tier, ps, floor)
				}
			}
		})
	}
}

// TestPhotoMetadata writes real EXIF and XMP into a JPEG and a HEIC, lets the
// server's scan index them, and checks the record says what the file says.
func TestPhotoMetadata(t *testing.T) {
	requirePhotoTools(t)
	if !photometa.Available() {
		t.Skip("exiftool not usable")
	}
	tags := []string{
		"-DateTimeOriginal=2020:05:17 10:20:30", "-CreateDate=2020:05:17 10:20:30", "-Make=Testmaker", "-Model=Camera One",
		"-GPSLatitude=37.7749", "-GPSLatitudeRef=N", "-GPSLongitude=122.4194", "-GPSLongitudeRef=W",
		"-XMP:Rating=4", "-XMP:Subject=Alpha", "-XMP:Subject+=beta gamma", "-XMP:Title=A title", "-XMP:Description=A description"}
	names := []string{}
	api := newAPI(t, config.Library{Type: config.MediaTypePhoto}, func(dir string) {
		for _, p := range []photo{{name: "meta-jpeg", w: 320, h: 240, orientation: 6, kind: "jpeg"}, {name: "meta-heic", w: 320, h: 240, orientation: 1, kind: "heic"}} {
			name, err := p.make(dir)
			if err != nil {
				t.Logf("%s not made: %v", p.name, err)
				continue
			}
			if err := exif(filepath.Join(dir, name), tags...); err != nil {
				t.Logf("%s: %v", p.name, err)
				continue
			}
			names = append(names, name)
		}
	})
	for _, name := range names {
		name := name
		t.Run(name, func(t *testing.T) {
			f := api.record(name)
			rec := map[string]any{"kind": "photo-meta", "source": name}
			chk := func(field string, ok bool, got any) {
				rec[field+"_ok"] = ok
				if !ok {
					t.Errorf("%s: the record has %v", field, got)
				}
			}
			chk("date", f.Date == "2020-05-17 10:20:30", f.Date)
			cam := ""
			if f.Photo != nil {
				cam = f.Photo.Camera
			}
			chk("camera", strings.Contains(cam, "Camera One"), cam)
			chk("rating", f.Rating != nil && *f.Rating == 4, f.Rating)
			chk("title", f.Title == "A title", f.Title)
			chk("comment", f.Comment == "A description", f.Comment)
			chk("keywords", len(f.Keywords) == 2 && f.Keywords[0] == "alpha" && f.Keywords[1] == "beta gamma", f.Keywords)
			gps := f.GPS != nil && len(f.GPS.Coordinates) == 2 &&
				math.Abs(f.GPS.Coordinates[0]+122.4194) < 1e-3 && math.Abs(f.GPS.Coordinates[1]-37.7749) < 1e-3
			chk("gps", gps, f.GPS)
			chk("size", (f.Width == 320 && f.Height == 240) || (f.Width == 240 && f.Height == 320), fmt.Sprintf("%dx%d", f.Width, f.Height))
			record("photo-meta "+name, rec)
		})
	}
}

// TestPhotoWrite writes a rating, title, comment, keywords and a location into
// a JPEG, a PNG and a HEIC through photowrite, reads them back with photometa,
// and checks the picture was not touched: the server's own rendering of it
// decodes to the same pixels before and after.
func TestPhotoWrite(t *testing.T) {
	requirePhotoTools(t)
	if !photowrite.Available() {
		t.Skip("exiftool not usable")
	}
	var names []string
	api := newAPI(t, config.Library{Type: config.MediaTypePhoto}, func(dir string) {
		for _, p := range []photo{{name: "w-jpeg", w: 320, h: 240, orientation: 6, kind: "jpeg"}, {name: "w-png", w: 320, h: 240, orientation: 1, kind: "png"},
			{name: "w-heic", w: 320, h: 240, orientation: 1, kind: "heic"}} {
			if name, err := p.make(dir); err != nil {
				t.Logf("%s not made: %v", p.name, err)
			} else {
				names = append(names, name)
			}
		}
	})
	rating, title, comment, gps := 5, "Written title", "Written comment", "37.7749, -122.4194"
	kw := []string{"one", "two words"}
	for _, name := range names {
		name := name
		t.Run(name, func(t *testing.T) {
			rec := map[string]any{"kind": "photo-write", "source": name}
			id := api.id(name)
			path := filepath.Join(api.lib.Path, name)
			// The rendered JPEG carries the file's metadata, so its bytes change with a
			// write; what must not change is the picture, so compare the decoded pixels.
			render := func() [32]byte {
				code, _, body := api.get("/api/files/" + id + "/view")
				if code != 200 {
					t.Fatalf("view: status %d", code)
				}
				_, _, px, err := rawJPEG(t.TempDir(), body)
				if err != nil {
					t.Fatal(err)
				}
				return sha256.Sum256(px)
			}
			before := render()
			if err := photowrite.Write(path, photowrite.Fields{Rating: &rating, Title: &title, Comment: &comment, Keywords: &kw, GPS: &gps}); err != nil {
				rec["write"] = "failed"
				record("photo-write "+name, rec)
				t.Fatalf("Write: %v", err)
			}
			metas, err := photometa.Extract([]string{path})
			if err != nil || len(metas) != 1 {
				t.Fatalf("Extract: %v", err)
			}
			m := metas[0]
			ok := m.Rating != nil && *m.Rating == 5 && m.Title == title && m.Description == comment &&
				len(m.Keywords) == 2 && m.GPSLat != nil && math.Abs(*m.GPSLat-37.7749) < 1e-3 && m.GPSLon != nil && math.Abs(*m.GPSLon+122.4194) < 1e-3
			rec["read_back_ok"] = ok
			if !ok {
				t.Errorf("read back %+v", m)
			}
			after := render()
			rec["picture_untouched"] = before == after
			if before != after {
				t.Errorf("the picture changed: a metadata write must not re-encode it")
			}
			record("photo-write "+name, rec)
		})
	}
}

// TestPhotoConvert converts photos between formats through the real
// photoconvert backend: the record keeps its id, the original is retired to the
// trash, the result is the card the right way up, the metadata is carried, and
// a lower quality is a smaller file.
func TestPhotoConvert(t *testing.T) {
	requirePhotoTools(t)
	if !photoconvert.Available() {
		t.Skip("no photo convert backend here")
	}
	t.Logf("backend: %s; HEIC: %v; JPEG: %v", photoconvert.BackendName(), photoconvert.Supports(photoconvert.HEIC), photoconvert.Supports(photoconvert.JPEG))
	type job struct {
		p      photo
		to     photoconvert.Format
		source string
	}
	jobs := []job{{photo{name: "c-jpeg-o6", w: 1600, h: 1200, orientation: 6, kind: "jpeg"}, photoconvert.HEIC, ""},
		{photo{name: "c-png", w: 800, h: 600, orientation: 1, kind: "png"}, photoconvert.JPEG, ""},
		{photo{name: "c-heic", w: 800, h: 600, orientation: 1, kind: "heic"}, photoconvert.JPEG, ""}}
	var names []string
	api := newAPI(t, config.Library{Type: config.MediaTypePhoto}, func(dir string) {
		for _, j := range jobs {
			name, err := j.p.make(dir)
			if err != nil {
				t.Logf("%s not made: %v", j.p.name, err)
				names = append(names, "")
				continue
			}
			if j.p.kind == "jpeg" {
				exif(filepath.Join(dir, name), "-DateTimeOriginal=2020:05:17 10:20:30", "-Make=Testmaker", "-Model=Camera One", "-GPSLatitude=37.7749", "-GPSLatitudeRef=N", "-GPSLongitude=122.4194", "-GPSLongitudeRef=W")
			}
			names = append(names, name)
		}
	})
	for i, j := range jobs {
		j, name := j, names[i]
		t.Run(j.p.name, func(t *testing.T) {
			if name == "" {
				t.Skip("source not made here")
			}
			if !photoconvert.Supports(j.to) {
				t.Skipf("the backend cannot write %s", j.to)
			}
			ctx := contextBG()
			rec := map[string]any{"kind": "photo-convert", "source": j.p.name, "to": string(j.to)}
			id := api.id(name)
			newRel, err := photoconvert.Convert(ctx, api.store, api.lib, name, photoconvert.Options{Format: j.to, Quality: 80, Warnf: func(f string, a ...any) { t.Logf(f, a...) }})
			if err != nil {
				rec["outcome"] = "failed"
				record("photo-convert "+j.p.name, rec)
				t.Fatalf("Convert: %v", err)
			}
			rec["outcome"] = "converted"
			if _, err := os.Stat(filepath.Join(api.lib.Path, trash.Dir, name)); err != nil {
				t.Errorf("the original is not in the trash: %v", err)
			}
			if rel, _, _, err := api.store.FileIdentity(ctx, id); err != nil || rel != newRel {
				t.Errorf("the record %s is at %q (%v), want %q: the id must survive", id, rel, err, newRel)
			}
			// The result, as the server shows it, is the card the right way up.
			code, _, body := api.get("/api/files/" + id + "/thumb?w=640")
			if code != 200 {
				t.Fatalf("thumb of the converted file: status %d", code)
			}
			w, h, px, err := rawJPEG(t.TempDir(), body)
			if err != nil {
				t.Fatal(err)
			}
			got, want := redCorner(px, w, h), orientCorner[j.p.orientation]
			rec["red_corner"] = got
			if got != want {
				t.Errorf("the converted file shows the red box %s, want %s", got, want)
			}
			if ref, err := expectedCard(j.p.w, j.p.h, j.p.orientation, w, h); err == nil {
				ps := framePSNR(px, ref)
				rec["picture_ok"] = ps >= 18
				if ps < 18 {
					t.Errorf("the converted picture is %.1f dB from the card", ps)
				}
			}
			if j.p.kind == "jpeg" {
				metas, err := photometa.Extract([]string{filepath.Join(api.lib.Path, newRel)})
				if err != nil || len(metas) != 1 {
					t.Fatalf("Extract: %v", err)
				}
				m := metas[0]
				kept := m.Date == "2020-05-17 10:20:30" && strings.Contains(m.Camera, "Camera One") && m.GPSLat != nil && math.Abs(*m.GPSLat-37.7749) < 1e-3
				rec["metadata_kept"] = kept
				if !kept {
					t.Errorf("the date, camera or location was lost in the conversion: %+v", m)
				}
			}
			record("photo-convert "+j.p.name, rec)
		})
	}
}

// TestPhotoConvertQuality: a lower quality is a smaller file, in each format
// the backend writes. The picture is noisy test video, so there is something to
// compress.
func TestPhotoConvertQuality(t *testing.T) {
	requirePhotoTools(t)
	if !photoconvert.Available() {
		t.Skip("no photo convert backend here")
	}
	for _, to := range []photoconvert.Format{photoconvert.JPEG, photoconvert.HEIC} {
		to := to
		t.Run(string(to), func(t *testing.T) {
			if !photoconvert.Supports(to) {
				t.Skipf("the backend cannot write %s", to)
			}
			sizes := map[int]int64{}
			for _, q := range []int{40, 90} {
				var name string
				api := newAPI(t, config.Library{Type: config.MediaTypePhoto}, func(dir string) {
					name = "n.png"
					if o, err := ffmpeg("-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=1280x960:rate=1:duration=1", "-frames:v", "1", filepath.Join(dir, name)); err != nil {
						t.Fatalf("%v: %s", err, o)
					}
				})
				newRel, err := photoconvert.Convert(contextBG(), api.store, api.lib, name, photoconvert.Options{Format: to, Quality: q, Warnf: func(string, ...any) {}})
				if err != nil {
					t.Fatalf("q=%d: %v", q, err)
				}
				fi, err := os.Stat(filepath.Join(api.lib.Path, newRel))
				if err != nil {
					t.Fatal(err)
				}
				sizes[q] = fi.Size()
			}
			record("photo-quality "+string(to), map[string]any{"kind": "photo-quality", "format": string(to), "smaller_at_lower_quality": sizes[40] < sizes[90]})
			if sizes[40] >= sizes[90] {
				t.Errorf("quality 40 gave %d bytes, quality 90 gave %d: a lower quality must be smaller", sizes[40], sizes[90])
			}
		})
	}
}
