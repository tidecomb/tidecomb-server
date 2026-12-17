package server

import (
	"bytes"
	"context"
	"image"
	_ "image/jpeg"
	// Registered so a PNG that slipped through is reported as "png" rather
	// than as an unhelpful unknown-format error.
	_ "image/png"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/thumbcache"
)

// photoLib builds a server over a photo library whose files are seeded with
// explicit dimensions, which is what the /full routing reads to decide
// between handing over the original bytes and rendering a capped copy.
// Callers write the actual bytes into the returned directory.
func photoLib(t *testing.T, files []db.File) (http.Handler, string) {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()

	libPath := t.TempDir()
	lib := config.Library{ID: "pics", Name: "Pics", Path: libPath, Type: config.MediaTypePhoto}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		f.Library = "pics"
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return h, libPath
}

// A web-native photo inside the ceiling is handed over untouched — no
// re-encode, so no generation loss on the common case.
func TestFullServesOriginalBytes(t *testing.T) {
	id := db.NewID()
	body := []byte("not really a jpeg, but the handler must not decode it")
	h, dir := photoLib(t, []db.File{{
		ID: id, Path: "a.jpg", Type: "photo", Size: int64(len(body)), Mtime: 1, LastSeen: 1,
		Width: 2000, Height: 1500,
	}})
	if err := os.WriteFile(filepath.Join(dir, "a.jpg"), body, 0o644); err != nil {
		t.Fatal(err)
	}

	w := request(t, h, "GET", "/api/files/"+id+"/full", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := w.Body.Bytes(); !bytes.Equal(got, body) {
		t.Errorf("body = %q, want the file's own bytes %q", got, body)
	}
	// Inline: this feeds an <img>, unlike /jpeg which is a download.
	if cd := w.Header().Get("Content-Disposition"); cd != "" {
		t.Errorf("Content-Disposition = %q, want none — /full renders inline", cd)
	}
	if cc := w.Header().Get("Cache-Control"); cc == "" {
		t.Error("expected a Cache-Control header so a re-inspect costs nothing")
	}
}

// Only photos have a full-resolution rendering. A video must be refused
// rather than falling through to its poster frame, so a caller learns the
// action does not apply.
func TestFullRefusesNonPhoto(t *testing.T) {
	h, _, videoID := mixedServer(t)
	w := send(t, h, "GET", "/api/files/"+videoID+"/full", "")
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415: %s", w.Code, w.Body.String())
	}
}

// A photo extension with no displayable rendering is refused rather than
// handed to ffmpeg. (Nothing indexes .tif as a photo today; the guard is
// what keeps that true if extsByKind ever grows.)
func TestFullRefusesUnsupportedFormat(t *testing.T) {
	id := db.NewID()
	h, dir := photoLib(t, []db.File{{
		ID: id, Path: "scan.tif", Type: "photo", Size: 4, Mtime: 1, LastSeen: 1,
		Width: 900, Height: 600,
	}})
	if err := os.WriteFile(filepath.Join(dir, "scan.tif"), []byte("tiff"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := request(t, h, "GET", "/api/files/"+id+"/full", "secret")
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415: %s", w.Code, w.Body.String())
	}
}

// The view tiers are allow-listed for the same reason the thumb sizes are:
// an arbitrary ?w= would let a caller fill the render cache.
func TestViewSizeAllowList(t *testing.T) {
	id := db.NewID()
	h, dir := photoLib(t, []db.File{{
		ID: id, Path: "a.jpg", Type: "photo", Size: 4, Mtime: 1, LastSeen: 1,
	}})
	if err := os.WriteFile(filepath.Join(dir, "a.jpg"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"1234", "abc", "999999", "0"} {
		got := request(t, h, "GET", "/api/files/"+id+"/view?w="+w, "secret")
		if got.Code != http.StatusBadRequest {
			t.Errorf("?w=%s: status = %d, want 400", w, got.Code)
		}
	}
	// An allow-listed tier gets past validation and on to rendering, which
	// this deliberately-invalid fixture then fails — the point is only that
	// the parameter itself is accepted.
	for _, w := range []string{"2048", "2560", "3840"} {
		got := request(t, h, "GET", "/api/files/"+id+"/view?w="+w, "secret")
		if got.Code == http.StatusBadRequest {
			t.Errorf("?w=%s was rejected, want it allow-listed", w)
		}
	}
}

// maxEdge must bound the *long* edge. It used to cap width alone, so a
// portrait render came back a third taller than its tier claimed and the
// /full ceiling would have passed a portrait 48 MP file straight through.
func TestGenerateImageCapsLongEdge(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	cases := []struct {
		name         string
		size         string
		maxEdge      int
		wantW, wantH int
	}{
		{"portrait", "3000x4000", 2048, 1536, 2048},
		{"landscape", "4000x3000", 2048, 2048, 1536},
		{"square", "4000x4000", 2048, 2048, 2048},
		// A source already inside the tier is left alone, never upscaled.
		{"small", "800x600", 2048, 800, 600},
	}
	for _, c := range cases {
		src := filepath.Join(dir, c.name+".jpg")
		if out, err := exec.Command("ffmpeg", "-v", "error",
			"-f", "lavfi", "-i", "testsrc=size="+c.size+":duration=1",
			"-frames:v", "1", "-y", src).CombinedOutput(); err != nil {
			t.Skipf("synthesizing %s: %v: %s", c.name, err, out)
		}
		dst := filepath.Join(dir, c.name+"-out.jpg")
		if err := generateImage(src, dst, 0, c.maxEdge, nil); err != nil {
			t.Fatalf("%s: generateImage: %v", c.name, err)
		}
		f, err := os.Open(dst)
		if err != nil {
			t.Fatal(err)
		}
		cfg, _, err := image.DecodeConfig(f)
		f.Close()
		if err != nil {
			t.Fatalf("%s: decoding the render: %v", c.name, err)
		}
		if cfg.Width != c.wantW || cfg.Height != c.wantH {
			t.Errorf("%s at maxEdge %d = %dx%d, want %dx%d",
				c.name, c.maxEdge, cfg.Width, cfg.Height, c.wantW, c.wantH)
		}
	}
}

// A photo past the ceiling is re-encoded down to it rather than handed over
// whole, which is the entire point of the cap.
func TestFullCapsOversizePhoto(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	id := db.NewID()
	h, dir := photoLib(t, []db.File{{
		ID: id, Path: "big.jpg", Type: "photo", Size: 1, Mtime: 1, LastSeen: 1,
		Width: 6000, Height: 8000, // portrait, past fullMaxEdge on the long edge
	}})
	src := filepath.Join(dir, "big.jpg")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=6000x8000:duration=1",
		"-frames:v", "1", "-y", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing the oversize photo: %v: %s", err, out)
	}

	w := request(t, h, "GET", "/api/files/"+id+"/full", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(w.Body.Bytes()))
	if err != nil {
		t.Fatalf("decoding the response: %v", err)
	}
	if cfg.Height != fullMaxEdge || cfg.Width != 4500 {
		t.Errorf("served %dx%d, want 4500x%d — the long edge must land on the cap",
			cfg.Width, cfg.Height, fullMaxEdge)
	}
	if int64(w.Body.Len()) >= mustSize(t, src) {
		t.Error("the capped render should be smaller than the original it replaced")
	}
}

// Renders must actually be JPEG. heif-thumbnailer writes PNG whatever the
// output file is named, so the HEIC path used to cache a PNG called .jpg and
// serve it as image/jpeg — browsers sniff it and render it, which is how a
// 5712px render came to cost 16.8 MB instead of ~2 MB, unnoticed.
func TestRenderHeifProducesJPEG(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if !haveHeifThumbnailer() && !haveHeifConvert() {
		t.Skip("libheif not available")
	}
	src := synthHEIC(t)
	dst := filepath.Join(t.TempDir(), "out.jpg")
	if err := generateImage(src, dst, 0, 2048, nil); err != nil {
		t.Fatalf("generateImage: %v", err)
	}
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	_, format, err := image.DecodeConfig(f)
	if err != nil {
		t.Fatalf("decoding the render: %v", err)
	}
	if format != "jpeg" {
		t.Errorf("HEIC rendered as %q, want jpeg — a mislabeled PNG costs several times the bytes", format)
	}
}

// testdata/rotated.heic is stored the way a phone stores a portrait: 160x120
// pixels, red on the left and blue on the right, with a quarter turn clockwise
// recorded both in the container and as EXIF Orientation 6. Upright it is
// 120x160, red above blue. It is a checked-in file so that the sips path and
// the libheif path (the container image) are held to the same input.
func TestHEICRenderIsUpright(t *testing.T) {
	if !haveSips() && !haveHeifThumbnailer() && !haveHeifConvert() {
		t.Skip("no HEIC decoder available")
	}
	dst := filepath.Join(t.TempDir(), "out.jpg")
	if err := generateImage(filepath.Join("testdata", "rotated.heic"), dst, 0, 160, nil); err != nil {
		t.Fatalf("generateImage: %v", err)
	}
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		t.Fatalf("decoding the render: %v", err)
	}
	size := img.Bounds().Size()
	if size.X != 120 || size.Y != 160 {
		t.Fatalf("render is %dx%d, want 120x160", size.X, size.Y)
	}
	if r, _, b, _ := img.At(60, 40).RGBA(); r < b {
		t.Error("top of the render is not red: turned the wrong way")
	}
	if r, _, b, _ := img.At(60, 120).RGBA(); b < r {
		t.Error("bottom of the render is not blue: turned the wrong way")
	}
	// A viewer that reads the tag would turn these upright pixels again.
	if haveExiftool() {
		out, err := exec.Command("exiftool", "-s3", "-n", "-Orientation", dst).CombinedOutput()
		if err != nil {
			t.Fatalf("exiftool: %v: %s", err, out)
		}
		if o := strings.TrimSpace(string(out)); o != "" && o != "1" {
			t.Errorf("render still carries orientation %s", o)
		}
	}
}

// synthHEIC is a small HEIC, made by whichever encoder this machine has.
func synthHEIC(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	jpg, heic := filepath.Join(dir, "src.jpg"), filepath.Join(dir, "a.heic")
	run := func(name string, args ...string) {
		if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", name, err, out)
		}
	}
	run("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=640x480", "-frames:v", "1", jpg)
	if _, err := exec.LookPath("heif-enc"); err == nil {
		run("heif-enc", "-o", heic, jpg)
	} else if _, err := exec.LookPath("sips"); err == nil {
		run("sips", "-s", "format", "heic", jpg, "--out", heic)
	} else {
		t.Skip("no HEIC encoder available")
	}
	return heic
}

// Every render this package writes has to round-trip through the cache
// name parser, or thumb_evict silently stops collecting it — which is
// exactly how the cache came to evict nothing at all.
func TestRenderCacheNamesArePrunable(t *testing.T) {
	for _, name := range []string{
		"view3840-0123456789abcdef01234567-1764642553-4096-0.jpg",
		"full6000-0123456789abcdef01234567-1764642553-4096-0.jpg",
		"thumb640-0123456789abcdef01234567-1764642553-4096-5.jpg",
		"thumb320-0123456789abcdef01234567-1764642553-4096-0-r1.jpg",
	} {
		if _, _, _, ok := thumbcache.ParseName(name); !ok {
			t.Errorf("ParseName(%q) = false; thumb_evict would never collect it", name)
		}
	}
}

func mustSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}
