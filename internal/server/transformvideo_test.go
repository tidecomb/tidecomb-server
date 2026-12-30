package server

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/hls"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", name, err, out)
	}
}

// turnServer serves one video, name, made by fill.
func turnServer(t *testing.T, name string, fill func(abs string)) (*Server, http.Handler, string, string) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe", "kid3-cli", "exiftool"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	ctx := context.Background()
	store := mtest.Store(t)
	lib := config.Library{ID: "videos", Name: "Videos", Path: t.TempDir(),
		Type: config.MediaTypeVideo, BackfillDate: config.BackfillDateNever}
	if err := store.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(lib.Path, name)
	fill(abs)
	if err := os.Chtimes(abs, taken, taken); err != nil {
		t.Fatal(err)
	}
	id := db.NewID()
	if err := store.PutFile(ctx, db.File{ID: id, Library: lib.ID, Path: name, Type: "video", LastSeen: 1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := scan.RefreshFile(ctx, store, lib, id); err != nil {
		t.Fatal(err)
	}
	h, closer := New(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return closer.(*Server), h, abs, id
}

// clip writes a landscape video with sound.
func clip(t *testing.T, abs string, extra ...string) {
	t.Helper()
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", "testsrc=size=640x360:rate=10:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest"}
	run(t, "ffmpeg", append(append(args, extra...), abs)...)
}

// covered adds chapters, subtitles, a 640x360 cover and tags to a clip.
func covered(t *testing.T, abs string) {
	t.Helper()
	dir := t.TempDir()
	base, cover := filepath.Join(dir, "base.mp4"), filepath.Join(dir, "cover.jpg")
	clip(t, base)
	run(t, "ffmpeg", "-v", "error", "-y", "-i", base, "-frames:v", "1", "-pix_fmt", "yuvj420p", cover)
	meta, subs := filepath.Join(dir, "chapters.txt"), filepath.Join(dir, "subs.srt")
	if err := os.WriteFile(meta, []byte(";FFMETADATA1\ntitle=Clip\ncreation_time=2020-03-04T05:06:07Z\n"+
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=1000\ntitle=\n"+
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=1000\nEND=2000\ntitle=Second\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subs, []byte("1\n00:00:00,000 --> 00:00:01,000\nhello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, "ffmpeg", "-v", "error", "-y", "-i", base, "-i", cover, "-i", subs, "-i", meta,
		"-map", "0", "-map", "1", "-map", "2", "-map_metadata", "3", "-map_chapters", "3",
		"-c", "copy", "-c:s", "mov_text", "-disposition:v:1", "attached_pic", abs)
	run(t, "kid3-cli", "-c", "set artist 'Someone'", "-c", "set keywords 'x, y'", "-c", "set rating 80",
		"-c", "set CATALOGNUMBER 'CN1'", "-c", "set 'Made With' 'a \"camera\"'", abs)
	run(t, "exiftool", "-q", "-overwrite_original", "-api", "QuickTimeHandler=1",
		"-UserData:GPSCoordinates=41.403380, 2.174030", "-Keys:GPSCoordinates=41.403380, 2.174030", abs)
}

type turned struct {
	File struct {
		Csig     string `json:"csig"`
		Rating   int    `json:"rating"`
		Date     string `json:"date"`
		Rotation int    `json:"rotation"`
	} `json:"file"`
	Notes []string `json:"notes"`
}

func turnVideo(t *testing.T, h http.Handler, id string, degrees int) turned {
	t.Helper()
	w := transform(t, h, id, degrees)
	if w.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s", w.Code, w.Body)
	}
	var r turned
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func displayRotation(t *testing.T, abs string) int {
	t.Helper()
	tech, err := mediainfo.Probe(abs)
	if err != nil {
		t.Fatal(err)
	}
	return scan.DisplayRotation(tech.Rotation)
}

func thumbSize(t *testing.T, h http.Handler, id string) image.Point {
	t.Helper()
	w := request(t, h, "GET", "/api/files/"+id+"/thumb", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("thumb: %d %s", w.Code, w.Body)
	}
	c, _, err := image.DecodeConfig(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	return image.Pt(c.Width, c.Height)
}

// Without a cover only header bytes change, wherever moov is, and csig with
// them. always_copy_tag_writes reaches the same bytes through a copy.
func TestTransformVideoInPlace(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, file string
		extra      []string
		copies     bool
	}{
		{"moov at the end", "a.mp4", nil, false},
		{"moov first", "a.m4v", []string{"-movflags", "+faststart", "-f", "mp4"}, false},
		{"mov", "a.mov", nil, false},
		{"always copy", "a.mp4", nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, h, abs, id := turnServer(t, c.file, func(abs string) { clip(t, abs, c.extra...) })
			if c.copies {
				if w := patchJSON(t, h, "/api/settings", "secret", map[string]any{"always_copy_tag_writes": true}); w.Code != http.StatusOK {
					t.Fatalf("settings: %d %s", w.Code, w.Body)
				}
			}
			orig, err := os.ReadFile(abs)
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(abs)
			if err != nil {
				t.Fatal(err)
			}
			first, _ := scan.ContentSignature(abs)
			sigs := map[string]bool{first: true}
			for i, want := range []int{90, 180, 270, 0} {
				r := turnVideo(t, h, id, 90)
				got, err := os.ReadFile(abs)
				if err != nil {
					t.Fatal(err)
				}
				changed := 0
				for j := range got {
					if len(got) == len(orig) && got[j] != orig[j] {
						changed++
					}
				}
				if len(got) != len(orig) || changed > 37 {
					t.Errorf("turn %d: %d bytes changed, size %d was %d", i+1, changed, len(got), len(orig))
				}
				if rot := displayRotation(t, abs); rot != want || len(r.Notes) != 0 {
					t.Errorf("turn %d: shown at %d, want %d; notes %v", i+1, rot, want, r.Notes)
				}
				if sig, _ := scan.ContentSignature(abs); r.File.Csig != sig || i < 3 && sigs[sig] {
					t.Errorf("turn %d: csig %q, file %q, already seen %v", i+1, r.File.Csig, sig, sigs[sig])
				}
				sigs[r.File.Csig] = true
				wantSize := image.Pt(640, 360)
				if want%180 != 0 {
					wantSize = image.Pt(360, 640)
				}
				if p := thumbSize(t, h, id); p.X*wantSize.Y != p.Y*wantSize.X {
					t.Errorf("turn %d: thumb %v, want the shape of %v", i+1, p, wantSize)
				}
				if i == 3 && !bytes.Equal(got, orig) {
					t.Error("four turns did not restore the file")
				}
			}
			after, err := os.Stat(abs)
			if err != nil {
				t.Fatal(err)
			}
			if os.SameFile(before, after) == c.copies {
				t.Errorf("written through a copy: %v, want %v", !os.SameFile(before, after), c.copies)
			}
			if !after.ModTime().After(taken) {
				t.Error("mtime did not advance, so backup tools would miss it")
			}

		})
	}
}

type holdings struct {
	Tags     *mp4tags.Tags
	Chapters []mediainfo.Chapter
	Streams  []string
	Created  string
	Location string
}

func contents(t *testing.T, abs string) holdings {
	t.Helper()
	tags, err := mp4tags.ParseFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	// Freeform keywords may move to the iTunes atom.
	delete(tags.Freeform, "KEYWORDS")
	tags = &mp4tags.Tags{Title: tags.Title, Artist: tags.Artist, Date: tags.Date, Rating: tags.Rating,
		Keywords: tags.Keywords, Freeform: tags.Freeform}
	tech, err := mediainfo.Probe(abs)
	if err != nil {
		t.Fatal(err)
	}
	out := holdings{Tags: tags, Chapters: tech.Chapters, Created: tech.Tags["creation_time"], Location: tech.Tags["location"]}
	for _, s := range tech.Streams {
		out.Streams = append(out.Streams, s.Type+" "+s.Codec)
	}
	return out
}

// A cover turns with the video, and everything else in the file is still
// there after several turns, tracks included.
func TestTransformVideoWithCover(t *testing.T) {
	t.Parallel()
	_, h, abs, id := turnServer(t, "a.mp4", func(abs string) { covered(t, abs) })
	want := contents(t, abs)
	if want.Location == "" || want.Created == "" || want.Tags.Rating != "80" || len(want.Tags.Freeform) != 2 || len(want.Chapters) != 2 {
		t.Fatalf("the test file is not as meant: %+v %+v", want, want.Tags)
	}
	sigs := map[string]bool{}
	for i, turn := range []struct{ degrees, shown int }{{90, 90}, {90, 180}, {-90, 90}, {180, 270}, {90, 0}} {
		r := turnVideo(t, h, id, turn.degrees)
		if rot := displayRotation(t, abs); rot != turn.shown {
			t.Errorf("turn %d: shown at %d, want %d", i+1, rot, turn.shown)
		}
		size := image.Pt(640, 360)
		if turn.shown%180 != 0 {
			size = image.Pt(360, 640)
		}
		if got := thumbSize(t, h, id); got != size {
			t.Errorf("turn %d: the cover is %v, want %v", i+1, got, size)
		}
		if r.File.Rating != 4 || len(r.Notes) != 0 || sigs[r.File.Csig] {
			t.Errorf("turn %d: rating %d, notes %v, csig seen before: %v", i+1, r.File.Rating, r.Notes, sigs[r.File.Csig])
		}
		sigs[r.File.Csig] = true
		if got := contents(t, abs); !reflect.DeepEqual(got, want) {
			t.Errorf("turn %d: the file holds\n%+v %+v, want\n%+v %+v", i+1, got, got.Tags, want, want.Tags)
		}
	}
	left, _ := os.ReadDir(filepath.Dir(abs))
	if len(left) != 1 {
		t.Errorf("work files left behind: %v", left)
	}
}

// ffmpeg drops a .mov's cover, so the video is turned without it and says so.
func TestTransformMovWithCover(t *testing.T) {
	t.Parallel()
	_, h, abs, id := turnServer(t, "a.mov", func(abs string) {
		mp4 := filepath.Join(t.TempDir(), "a.mp4")
		covered(t, mp4)
		b, err := os.ReadFile(mp4)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, b, 0o644); err != nil {
			t.Fatal(err)
		}
	})
	size := func() int64 {
		st, err := os.Stat(abs)
		if err != nil {
			t.Fatal(err)
		}
		return st.Size()
	}
	was := size()
	r := turnVideo(t, h, id, 90)
	if len(r.Notes) != 1 || displayRotation(t, abs) != 90 || size() != was {
		t.Errorf("notes %v, shown at %d, size %d was %d", r.Notes, displayRotation(t, abs), size(), was)
	}
	if c, _ := mp4tags.Covers(abs); len(c) != 1 {
		t.Errorf("%d covers, want the one it had", len(c))
	}
}

// A file whose cover cannot be turned is left byte for byte as it was.
func TestTransformVideoFailedRemux(t *testing.T) {
	t.Parallel()
	_, h, abs, id := turnServer(t, "a.mp4", func(abs string) {
		covered(t, abs)
		b, err := os.ReadFile(abs)
		if err != nil {
			t.Fatal(err)
		}
		// Keep the picture's place and spoil its data.
		at := bytes.Index(b, []byte("covr"))
		if at < 0 {
			t.Fatal("no cover")
		}
		for i := at + 24; i < at+2000; i++ {
			b[i] = 0
		}
		if err := os.WriteFile(abs, b, 0o644); err != nil {
			t.Fatal(err)
		}
	})
	orig, _ := os.ReadFile(abs)
	if w := transform(t, h, id, 90); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("%d %s, want 422", w.Code, w.Body)
	}
	if got, _ := os.ReadFile(abs); !bytes.Equal(got, orig) {
		t.Error("the original changed")
	}
	if left, _ := os.ReadDir(filepath.Dir(abs)); len(left) != 1 {
		t.Errorf("work files left behind: %v", left)
	}
}

// An unusable matrix is fixed; a scaled one may be meant, and is refused.
func TestTransformVideoOddMatrix(t *testing.T) {
	t.Parallel()
	set := func(m []byte) func(string) {
		return func(abs string) {
			clip(t, abs)
			b, err := os.ReadFile(abs)
			if err != nil {
				t.Fatal(err)
			}
			at := bytes.Index(b, []byte("tkhd")) + 4 + 40
			copy(b[at:at+36], m)
			if err := os.WriteFile(abs, b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	_, h, abs, id := turnServer(t, "a.mp4", set(make([]byte, 36)))
	turnVideo(t, h, id, 90)
	if got := displayRotation(t, abs); got != 90 {
		t.Errorf("an all-zero matrix ends at %d, want 90", got)
	}
	_, h, abs, id = turnServer(t, "a.mp4", set([]byte{0, 2, 0, 0}))
	orig, _ := os.ReadFile(abs)
	w := transform(t, h, id, 90)
	if got, _ := os.ReadFile(abs); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "scaled") || !bytes.Equal(got, orig) {
		t.Errorf("a scaled matrix: %d %s, changed %v", w.Code, w.Body, !bytes.Equal(got, orig))
	}
}

// A playing HLS session holds segments made the old way up.
func TestTransformVideoDropsHLSSession(t *testing.T) {
	t.Parallel()
	s, h, abs, id := turnServer(t, "a.mp4", func(abs string) { clip(t, abs) })
	for _, key := range []string{"someone\x00" + id, "someone\x00" + db.NewID()} {
		if _, err := s.fallbacks.session(context.Background(), key, hls.Options{Src: abs, Duration: 2,
			Plan: hls.PlanFor("h264", "aac"), FileID: id}); err != nil {
			t.Fatal(err)
		}
	}
	turnVideo(t, h, id, 90)
	if s.fallbacks.has("someone\x00"+id) || len(s.fallbacks.m) != 1 {
		t.Errorf("%d sessions left, want only the other file's", len(s.fallbacks.m))
	}
}

// A tag edit waits for a rotation of the same file.
func TestPatchWaitsForTheFileLock(t *testing.T) {
	t.Parallel()
	s, h, _, id := turnServer(t, "a.mp4", func(abs string) { clip(t, abs) })
	unlock := s.lockFile(id)
	done := make(chan int, 1)
	go func() { done <- patchJSON(t, h, "/api/files/"+id, "secret", map[string]any{"rating": 3}).Code }()
	select {
	case code := <-done:
		t.Fatalf("the edit finished (%d) while the file was locked", code)
	case <-time.After(300 * time.Millisecond):
	}
	unlock()
	if code := <-done; code != http.StatusOK {
		t.Errorf("the edit after the lock: %d", code)
	}
}
