package server

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// taken is the mtime the test photos have had since before the request.
var taken = time.Date(2020, 3, 4, 5, 6, 7, 0, time.Local)

// transformServer serves a photo library holding the given files, each
// indexed without a date backfill.
func transformServer(t *testing.T, files ...string) (http.Handler, *db.Store, config.Library, map[string]string) {
	t.Helper()
	ctx := context.Background()
	store := mtest.Store(t)
	lib := config.Library{ID: "photos", Name: "Photos", Path: t.TempDir(),
		Type: config.MediaTypePhoto, BackfillDate: config.BackfillDateNever}
	if err := store.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 64, 32)), nil); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, name := range files {
		abs := filepath.Join(lib.Path, name)
		if err := os.WriteFile(abs, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(abs, taken, taken); err != nil {
			t.Fatal(err)
		}
		ids[name] = db.NewID()
		if err := store.PutFile(ctx, db.File{ID: ids[name], Library: lib.ID, Path: name,
			Type: "photo", LastSeen: 1}); err != nil {
			t.Fatal(err)
		}
	}
	h, closer := New(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return h, store, lib, ids
}

func transform(t *testing.T, h http.Handler, id string, degrees int) *httptest.ResponseRecorder {
	t.Helper()
	return postJSON(t, h, "/api/files/"+id+"/transform", "secret", map[string]any{"rotate": degrees})
}

func needExiftool(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("exiftool"); err != nil {
		t.Skip("exiftool not installed")
	}
}

func TestTransformRefusals(t *testing.T) {
	needExiftool(t)
	h, store, lib, ids := transformServer(t, "a.jpg", "a.png", "a.cr2", "a.mp4", "a.mkv", "a.m4a")
	ctx := context.Background()
	for _, c := range []struct {
		file    string
		degrees int
		want    int
	}{
		{"a.jpg", 45, http.StatusBadRequest},
		{"a.jpg", 0, http.StatusBadRequest},
		{"a.jpg", 270, http.StatusBadRequest},
		{"a.png", 90, http.StatusUnprocessableEntity},
		{"a.cr2", 90, http.StatusUnprocessableEntity},
	} {
		if w := transform(t, h, ids[c.file], c.degrees); w.Code != c.want {
			t.Errorf("%s by %d: %d %s, want %d", c.file, c.degrees, w.Code, w.Body, c.want)
		}
	}
	// Video and audio are told apart by kind, whatever library holds them.
	for _, c := range []struct {
		name, kind string
		want       int
	}{
		{"a.mp4", "video", http.StatusUnprocessableEntity}, // not really a video
		{"a.mkv", "video", http.StatusUnprocessableEntity},
		{"a.m4a", "audio", http.StatusBadRequest},
	} {
		if err := store.PutFile(ctx, db.File{ID: ids[c.name], Library: lib.ID, Path: c.name,
			Type: c.kind, LastSeen: 1}); err != nil {
			t.Fatal(err)
		}
		if w := transform(t, h, ids[c.name], 90); w.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, w.Code, w.Body, c.want)
		}
	}
	if w := transform(t, h, db.NewID(), 90); w.Code != http.StatusNotFound {
		t.Errorf("unknown id: %d, want 404", w.Code)
	}
	// Offline: the record stays, the write is refused.
	if err := os.Rename(lib.Path, lib.Path+".away"); err != nil {
		t.Fatal(err)
	}
	if w := transform(t, h, ids["a.jpg"], 90); w.Code != http.StatusConflict {
		t.Errorf("offline: %d %s, want 409", w.Code, w.Body)
	}
}

// Rotating moves the file's mtime, so it must not be what dates a photo.
func TestTransformDates(t *testing.T) {
	needExiftool(t)
	for _, c := range []struct {
		name, backfill, want string
	}{
		{"library that dates from mtime", config.BackfillDateAlways, "2020-03-04 05:06:07"},
		{"library that does not", config.BackfillDateNever, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, store, lib, ids := transformServer(t, "a.jpg")
			ctx := context.Background()
			// Indexed while dateless, as before the library took up backfill.
			if _, _, err := scan.RefreshFile(ctx, store, lib, ids["a.jpg"]); err != nil {
				t.Fatal(err)
			}
			lib.BackfillDate = c.backfill
			if err := store.SaveLibrary(ctx, &lib); err != nil {
				t.Fatal(err)
			}
			abs := filepath.Join(lib.Path, "a.jpg")

			// Twice: the second meets a file whose mtime is already now.
			for i := range 2 {
				w := transform(t, h, ids["a.jpg"], 90)
				if w.Code != http.StatusOK {
					t.Fatalf("rotate: %d %s", w.Code, w.Body)
				}
				var resp struct {
					File struct {
						Date string `json:"date"`
						Size int64  `json:"size"`
						Csig string `json:"csig"`
					} `json:"file"`
					Notes []string `json:"notes"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				if resp.File.Date != c.want {
					t.Errorf("turn %d: date %q, want %q", i+1, resp.File.Date, c.want)
				}
				st, err := os.Stat(abs)
				if err != nil {
					t.Fatal(err)
				}
				csig, _ := scan.ContentSignature(abs)
				if resp.File.Size != st.Size() || resp.File.Csig != csig || resp.Notes == nil {
					t.Errorf("turn %d: record size %d csig %q, file %d %q, notes %v",
						i+1, resp.File.Size, resp.File.Csig, st.Size(), csig, resp.Notes)
				}
				if !st.ModTime().After(taken) {
					t.Errorf("turn %d: mtime did not advance, so backup tools would miss it", i+1)
				}
			}
		})
	}
}

// Two rotations within a second leave the size alone; the second must not be
// served the first one's render.
func TestTransformRendersAfresh(t *testing.T) {
	needExiftool(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	h, _, lib, ids := transformServer(t, "a.jpg")
	abs := filepath.Join(lib.Path, "a.jpg")
	second := time.Now().Truncate(time.Second)

	shown := func(degrees int, nanos time.Duration) image.Point {
		t.Helper()
		if w := transform(t, h, ids["a.jpg"], degrees); w.Code != http.StatusOK {
			t.Fatalf("rotate: %d %s", w.Code, w.Body)
		}
		// Pin both rotations to one second rather than race for it.
		if err := os.Chtimes(abs, second.Add(nanos), second.Add(nanos)); err != nil {
			t.Fatal(err)
		}
		w := request(t, h, "GET", "/api/files/"+ids["a.jpg"]+"/thumb", "secret")
		if w.Code != http.StatusOK {
			t.Fatalf("thumb: %d %s", w.Code, w.Body)
		}
		img, err := jpeg.DecodeConfig(w.Body)
		if err != nil {
			t.Fatal(err)
		}
		return image.Pt(img.Width, img.Height)
	}
	if got := shown(90, 100*time.Millisecond); got != image.Pt(32, 64) {
		t.Fatalf("after one turn the thumb is %v, want 32x64", got)
	}
	if got := shown(90, 200*time.Millisecond); got != image.Pt(64, 32) {
		t.Errorf("after two turns the thumb is %v, want 64x32", got)
	}
}
