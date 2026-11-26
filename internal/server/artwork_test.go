package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// TC-0187 stage 6: setting an audio file's artwork through the API. Every file
// here is synthetic (ffmpeg sine plus a generated picture); never a real one.

func requireKid3(t *testing.T) {
	t.Helper()
	requireFFmpeg(t)
	if !tagwrite.Available() {
		t.Skip("kid3-cli not installed")
	}
}

// solid is a w x h picture of one colour, encoded as "jpeg" or "png".
func solid(t *testing.T, format string, w, h int, c color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	var err error
	switch format {
	case "jpeg":
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95})
	case "png":
		err = png.Encode(&buf, img)
	case "gif":
		err = gif.Encode(&buf, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

var (
	green  = color.RGBA{G: 255, A: 255}
	yellow = color.RGBA{R: 255, G: 255, A: 255}
)

type artworkEnv struct {
	t       *testing.T
	store   *db.Store
	handler http.Handler
	dir     string
	lib     *config.Library
}

func newArtworkEnv(t *testing.T) *artworkEnv {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()
	dir := t.TempDir()
	lib := config.Library{ID: "tracks", Name: "Tracks", Path: dir, Type: config.MediaTypeAudio}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetLibrary(ctx, "tracks")
	if err != nil {
		t.Fatal(err)
	}
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return &artworkEnv{t: t, store: s, handler: h, dir: dir, lib: got}
}

// add indexes a file already on disk and returns its id.
func (e *artworkEnv) add(name string) string {
	e.t.Helper()
	f := db.File{ID: db.NewID(), Library: "tracks", Path: name, Type: "audio", LastSeen: 1}
	if err := e.store.PutFile(context.Background(), f); err != nil {
		e.t.Fatal(err)
	}
	if _, _, err := scan.RefreshFile(context.Background(), e.store, *e.lib, f.ID); err != nil {
		e.t.Fatalf("extracting %s: %v", name, err)
	}
	return f.ID
}

func (e *artworkEnv) put(id string, body []byte, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("PUT", "/api/files/"+id+"/artwork", bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, req)
	return w
}

// centre decodes /thumb at 640 and returns its middle pixel.
func (e *artworkEnv) centre(id string) color.Color {
	e.t.Helper()
	rec := adminReq(e.t, e.handler, "GET", "/api/files/"+id+"/thumb?w=640", "")
	if rec.Code != http.StatusOK {
		e.t.Fatalf("thumb: %d %s", rec.Code, rec.Body)
	}
	img, _, err := image.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		e.t.Fatal(err)
	}
	b := img.Bounds()
	return img.At(b.Dx()/2, b.Dy()/2)
}

// closeTo reports whether c is within a JPEG's rounding of want.
func closeTo(c color.Color, want color.RGBA) bool {
	r, g, b, _ := c.RGBA()
	d := func(a uint32, w uint8) bool {
		x := int(a >> 8)
		return x-int(w) < 40 && int(w)-x < 40
	}
	return d(r, want.R) && d(g, want.G) && d(b, want.B)
}

// audioMD5 hashes the decoded audio stream, so a write that damaged the audio
// (not just the tag) cannot hide behind an unchanged file name.
func audioMD5(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-v", "error", "-i", path, "-map", "0:a", "-f", "md5", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("hashing audio of %s: %v: %s", filepath.Base(path), err, out)
	}
	return strings.TrimSpace(string(out))
}

func pictureCount(t *testing.T, path string) int {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v",
		"-show_entries", "stream=index", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(out)))
}

func fileHash(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// TestArtworkSetOnEveryFormat: a track with no picture gains one, a track with
// one has it replaced (never a second added), in mp3, m4a and flac, JPEG and
// PNG; /thumb draws what was sent, the record says it has a cover, and the
// decoded audio is bit-for-bit what it was.
func TestArtworkSetOnEveryFormat(t *testing.T) {
	requireKid3(t)
	e := newArtworkEnv(t)
	cases := []struct {
		name   string
		art    int // existing picture edge, 0 = none
		format string
		want   color.RGBA
	}{
		{"none.mp3", 0, "jpeg", green},
		{"one.mp3", 300, "png", yellow},
		{"none.m4a", 0, "png", yellow},
		{"one.m4a", 300, "jpeg", green},
		{"none.flac", 0, "jpeg", green},
		{"one.flac", 300, "png", yellow},
	}
	for _, c := range cases {
		synthAudioWithArt(t, e.dir, c.name, c.art)
		id := e.add(c.name)
		abs := filepath.Join(e.dir, c.name)
		before := audioMD5(t, abs)

		w := e.put(id, solid(t, c.format, 500, 500, c.want), "secret")
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", c.name, w.Code, w.Body)
		}
		if !strings.Contains(w.Body.String(), `"has_cover":true`) {
			t.Errorf("%s: the returned record does not say it has a cover: %s", c.name, w.Body)
		}
		if got := pictureCount(t, abs); got != 1 {
			t.Errorf("%s: %d pictures after the write, want exactly 1", c.name, got)
		}
		if after := audioMD5(t, abs); after != before {
			t.Errorf("%s: the decoded audio changed (%s -> %s)", c.name, before, after)
		}
		if px := e.centre(id); !closeTo(px, c.want) {
			t.Errorf("%s: /thumb centre is %v, want the picture that was sent (%v)", c.name, px, c.want)
		}
	}
}

// TestArtworkSetTwiceReplacesNeverAppends: a second set is a replacement.
func TestArtworkSetTwiceReplacesNeverAppends(t *testing.T) {
	requireKid3(t)
	e := newArtworkEnv(t)
	synthAudioWithArt(t, e.dir, "t.mp3", 0)
	id := e.add("t.mp3")
	// A second apart, on purpose: the thumbnail cache is keyed on mtime in whole
	// seconds plus file size, and replacing a picture usually leaves the FILE
	// the same size (kid3 absorbs it into the tag's padding). Two writes inside
	// one second would be served the first picture's cache entry. That is the
	// existing cache key's property, not this endpoint's; see TC-0187.
	for i, c := range []color.RGBA{green, yellow, green} {
		if i > 0 {
			time.Sleep(1100 * time.Millisecond)
		}
		if w := e.put(id, solid(t, "jpeg", 400, 400, c), "secret"); w.Code != http.StatusOK {
			t.Fatalf("set %d: %d %s", i, w.Code, w.Body)
		}
		if got := pictureCount(t, filepath.Join(e.dir, "t.mp3")); got != 1 {
			t.Fatalf("set %d: %d pictures, want 1", i, got)
		}
		if px := e.centre(id); !closeTo(px, c) {
			t.Errorf("set %d: centre %v, want %v", i, px, c)
		}
	}
}

// TestArtworkSetKeepsTagsAndRating: the write is an artwork edit and nothing
// else; a star rating, in the two formats that carry one, is the tag most
// easily lost by a rewrite.
func TestArtworkSetKeepsTagsAndRating(t *testing.T) {
	requireKid3(t)
	e := newArtworkEnv(t)
	for _, name := range []string{"r.mp3", "r.m4a"} {
		synthAudioWithArt(t, e.dir, name, 0)
		abs := filepath.Join(e.dir, name)
		title, stars := "Kept Title", 4
		if err := tagwrite.Write(abs, tagwrite.Fields{Title: &title, Rating: &stars}); err != nil {
			t.Fatalf("%s: tagging: %v", name, err)
		}
		id := e.add(name)
		w := e.put(id, solid(t, "jpeg", 300, 300, green), "secret")
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
		got := w.Body.String()
		if !strings.Contains(got, `"title":"Kept Title"`) || !strings.Contains(got, `"rating":4`) {
			t.Errorf("%s: title or rating lost by the artwork write: %s", name, got)
		}
	}
}

// TestArtworkSetRefusesAFileWithSeveralPictures: kid3 replaces the FIRST picture
// whatever its type, so on a front-and-back file it would replace the wrong one.
// The file is refused and its bytes are untouched.
func TestArtworkSetRefusesAFileWithSeveralPictures(t *testing.T) {
	requireKid3(t)
	e := newArtworkEnv(t)
	synthAudioTwoPictures(t, e.dir, "two.mp3", 300, 900)
	id := e.add("two.mp3")
	abs := filepath.Join(e.dir, "two.mp3")
	before := fileHash(t, abs)
	w := e.put(id, solid(t, "jpeg", 400, 400, green), "secret")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "2 pictures") {
		t.Fatalf("got %d %s, want 409 naming the count", w.Code, w.Body)
	}
	if fileHash(t, abs) != before {
		t.Error("the refused file was modified")
	}
}

// TestArtworkSetRefusals: every way a request is turned away, and that none of
// them changes the file.
func TestArtworkSetRefusals(t *testing.T) {
	requireKid3(t)
	e := newArtworkEnv(t)
	synthAudioWithArt(t, e.dir, "ok.mp3", 0)
	id := e.add("ok.mp3")
	abs := filepath.Join(e.dir, "ok.mp3")
	before := fileHash(t, abs)

	// A format Tidecomb does not write: refused before the body is read.
	for _, name := range []string{"x.ogg", "x.wav", "x.opus"} {
		if err := os.WriteFile(filepath.Join(e.dir, name), []byte("not really audio"), 0o644); err != nil {
			t.Fatal(err)
		}
		other := db.File{ID: db.NewID(), Library: "tracks", Path: name, Type: "audio", LastSeen: 1}
		if err := e.store.PutFile(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		if w := e.put(other.ID, solid(t, "jpeg", 300, 300, green), "secret"); w.Code != http.StatusUnsupportedMediaType {
			t.Errorf("%s: got %d, want 415", name, w.Code)
		}
	}

	big := make([]byte, maxArtworkBytes+1)
	cases := []struct {
		name string
		id   string
		body []byte
		tok  string
		want int
	}{
		{"a GIF is not a JPEG or PNG", id, solid(t, "gif", 100, 100, green), "secret", http.StatusUnsupportedMediaType},
		{"garbage", id, []byte("hello, not a picture"), "secret", http.StatusUnsupportedMediaType},
		{"an empty body", id, nil, "secret", http.StatusUnsupportedMediaType},
		{"over the byte cap", id, big, "secret", http.StatusRequestEntityTooLarge},
		{"over the dimension cap", id, solid(t, "png", maxArtworkEdge+1, 2, green), "secret", http.StatusUnprocessableEntity},
		{"an unknown file", "ffffffffffffffffffffffff", solid(t, "jpeg", 300, 300, green), "secret", http.StatusNotFound},
		{"no credentials", id, solid(t, "jpeg", 300, 300, green), "", http.StatusUnauthorized},
	}
	for _, c := range cases {
		if w := e.put(c.id, c.body, c.tok); w.Code != c.want {
			t.Errorf("%s: got %d %s, want %d", c.name, w.Code, w.Body, c.want)
		}
	}
	if fileHash(t, abs) != before {
		t.Error("a refused request modified the file")
	}
	assertNoLeftovers(t, e.dir)
}

// assertNoLeftovers: no temp copy or picture is left in the library, where the
// scan would index it or it would sit forever.
func assertNoLeftovers(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), ".") {
			t.Errorf("left in the library: %s", en.Name())
		}
	}
}

// TestArtworkSetNeedsWriteAccessAndAnAudioFile: a viewer reads but cannot
// write; a video is not audio.
func TestArtworkSetNeedsWriteAccessAndAnAudioFile(t *testing.T) {
	requireKid3(t)
	e := newArtworkEnv(t)
	synthAudioWithArt(t, e.dir, "v.mp3", 0)
	id := e.add("v.mp3")
	createUser(t, e.handler, `{"username":"viewer1","password":"passphrase1","roles":{"tracks":"viewer"}}`)
	viewer := login(t, e.handler, "viewer1", "passphrase1")
	req := httptest.NewRequest("PUT", "/api/files/"+id+"/artwork", bytes.NewReader(solid(t, "jpeg", 300, 300, green)))
	req.AddCookie(viewer)
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("viewer: got %d, want 403", w.Code)
	}

	// A video file in a video library.
	srv, h, _, alpha := newTestServer(t)
	_ = srv
	req = httptest.NewRequest("PUT", "/api/files/"+alpha+"/artwork", bytes.NewReader(solid(t, "jpeg", 300, 300, green)))
	req.Header.Set("Authorization", "Bearer secret")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("a video: got %d %s, want 400", w.Code, w.Body)
	}
}

// TestArtworkSetConflictOnUnwritableMount: the mount gate every write endpoint has.
func TestArtworkSetConflictOnUnwritableMount(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the write bit")
	}
	requireKid3(t)
	e := newArtworkEnv(t)
	synthAudioWithArt(t, e.dir, "ro.mp3", 0)
	id := e.add("ro.mp3")
	if err := os.Chmod(e.dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(e.dir, 0o755) })
	if w := e.put(id, solid(t, "jpeg", 300, 300, green), "secret"); w.Code != http.StatusConflict {
		t.Errorf("got %d %s, want 409", w.Code, w.Body)
	}
}

// TestArtworkSetWithoutKid3IsUnavailable: the tool that writes is missing, so
// say so (503) rather than fail halfway.
func TestArtworkSetWithoutKid3IsUnavailable(t *testing.T) {
	requireKid3(t)
	e := newArtworkEnv(t)
	synthAudioWithArt(t, e.dir, "k.mp3", 0)
	id := e.add("k.mp3")
	t.Setenv("PATH", t.TempDir())
	if w := e.put(id, solid(t, "jpeg", 300, 300, green), "secret"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("got %d %s, want 503", w.Code, w.Body)
	}
}

// TestArtworkSetConcurrently: two writers on one file end with one valid file
// holding exactly one picture and the audio intact. The atomic rename means
// the last writer wins; neither can leave a half-written file.
func TestArtworkSetConcurrently(t *testing.T) {
	requireKid3(t)
	e := newArtworkEnv(t)
	synthAudioWithArt(t, e.dir, "c.mp3", 0)
	id := e.add("c.mp3")
	abs := filepath.Join(e.dir, "c.mp3")
	before := audioMD5(t, abs)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, c := range []color.RGBA{green, yellow} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = e.put(id, solid(t, "jpeg", 400, 400, c), "secret").Code
		}()
	}
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Errorf("writer %d: %d", i, code)
		}
	}
	if got := pictureCount(t, abs); got != 1 {
		t.Errorf("%d pictures after two writers, want 1", got)
	}
	if audioMD5(t, abs) != before {
		t.Error("the audio changed")
	}
	assertNoLeftovers(t, e.dir)
}
