package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/audiocut"
	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/loudness"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// fakeMeasure replaces ffmpeg for one test.
func fakeMeasure(t *testing.T, fn func(ctx context.Context, path string) (loudness.Result, error)) {
	t.Helper()
	old := measureLoudness
	measureLoudness = fn
	t.Cleanup(func() { measureLoudness = old })
}

func loudnessLibrary(t *testing.T) (*db.Store, config.Library) {
	t.Helper()
	s := mtest.Store(t)
	lib := config.Library{ID: "music", Name: "music", Path: t.TempDir(), Type: config.MediaTypeAudio}
	if err := s.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	return s, lib
}

// putAudio writes a file and an index row that describes it.
func putAudio(t *testing.T, s *db.Store, lib config.Library, name string) db.File {
	t.Helper()
	abs := filepath.Join(lib.Path, name)
	if err := os.WriteFile(abs, []byte("audio "+name), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		t.Fatal(err)
	}
	f := db.File{ID: db.NewID(), Library: lib.ID, Path: name, Type: "audio", Size: st.Size(), Mtime: st.ModTime().Unix()}
	if err := s.PutFile(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	return f
}

func loudnessOf(t *testing.T, s *db.Store, lib, path string) *db.Loudness {
	t.Helper()
	f, ok, err := s.FileByLibraryPath(context.Background(), lib, path)
	if err != nil || !ok {
		t.Fatalf("%s: found %v, err %v", path, ok, err)
	}
	return f.Loudness
}

func TestMeasureLoudnessRecords(t *testing.T) {
	ctx := context.Background()
	s, lib := loudnessLibrary(t)
	for _, n := range []string{"broken.mp3", "changed.mp3", "gone.mp3", "killed.mp3", "loud.mp3", "silent.mp3"} {
		putAudio(t, s, lib, n)
	}
	if err := os.Remove(filepath.Join(lib.Path, "gone.mp3")); err != nil {
		t.Fatal(err)
	}
	fakeMeasure(t, func(_ context.Context, p string) (loudness.Result, error) {
		switch filepath.Base(p) {
		case "broken.mp3":
			return loudness.Result{}, fmt.Errorf("%w: bad data", loudness.ErrUnreadable)
		case "changed.mp3":
			return loudness.Result{Integrated: -9}, os.WriteFile(p, []byte("somebody replaced this one"), 0o644)
		case "killed.mp3":
			return loudness.Result{}, errors.New("signal: killed")
		case "silent.mp3":
			return loudness.Result{Silent: true}, nil
		}
		return loudness.Result{Integrated: -17.2, TruePeak: -4.3}, nil
	})
	var last [2]int
	res, err := MeasureLoudness(ctx, s, lib, func(d, n int) { last = [2]int{d, n} })
	if err != nil {
		t.Fatal(err)
	}
	if want := (LoudnessResult{Measured: 1, Silent: 1, Unreadable: 1, Skipped: 3}); res != want {
		t.Errorf("result %+v, want %+v", res, want)
	}
	if last != [2]int{6, 6} {
		t.Errorf("last progress %v", last)
	}
	l := loudnessOf(t, s, lib.ID, "loud.mp3")
	if l == nil || l.Status != db.LoudnessMeasured || *l.IntegratedLUFS != -17.2 || *l.TruePeakDBTP != -4.3 {
		t.Errorf("loud: %+v", l)
	}
	for name, status := range map[string]string{"silent.mp3": db.LoudnessSilent, "broken.mp3": db.LoudnessUnreadable} {
		if l := loudnessOf(t, s, lib.ID, name); l == nil || l.Status != status || l.IntegratedLUFS != nil || l.TruePeakDBTP != nil {
			t.Errorf("%s: %+v, want only status %s", name, l, status)
		}
	}
	// What was not the file's fault is left for next time; the rest is not retried.
	left, err := s.LoudnessPending(ctx, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range left {
		names = append(names, f.Path)
	}
	if fmt.Sprint(names) != "[changed.mp3 gone.mp3 killed.mp3]" {
		t.Errorf("left to measure: %v", names)
	}
}

// A result for a file whose record moved on while it was measured is dropped.
func TestMeasureLoudnessRefusesStaleResult(t *testing.T) {
	ctx := context.Background()
	s, lib := loudnessLibrary(t)
	f := putAudio(t, s, lib, "a.mp3")
	row := db.FileRow{ID: f.ID, Mtime: f.Mtime, Size: f.Size + 1}
	if ok, err := s.SetLoudness(ctx, row, db.Loudness{Status: db.LoudnessSilent}); ok || err != nil {
		t.Errorf("stored a stale result: %v, %v", ok, err)
	}
	if l := loudnessOf(t, s, lib.ID, "a.mp3"); l != nil {
		t.Errorf("recorded %+v", l)
	}
}

func TestMeasureLoudnessCancelKeepsWhatItDid(t *testing.T) {
	s, lib := loudnessLibrary(t)
	for i := range 20 {
		putAudio(t, s, lib, fmt.Sprintf("%02d.mp3", i))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fakeMeasure(t, func(ctx context.Context, p string) (loudness.Result, error) {
		if filepath.Base(p) >= "05.mp3" {
			<-ctx.Done()
			return loudness.Result{}, ctx.Err()
		}
		return loudness.Result{Integrated: -9, TruePeak: -1}, nil
	})
	res, err := MeasureLoudness(ctx, s, lib, func(d, _ int) {
		if d == 5 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want canceled", err)
	}
	n, err := s.CountLoudnessPending(context.Background(), lib.ID)
	if err != nil || res != (LoudnessResult{Measured: 5}) || n != 15 {
		t.Errorf("result %+v with %d left, err %v", res, n, err)
	}
}

// TestLoudnessLifetime follows one song's numbers through everything that can
// happen to a file: they stay when the audio is the same and go when it may not be.
func TestLoudnessLifetime(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	ctx := context.Background()
	ffmpeg := func(t *testing.T, args ...string) {
		t.Helper()
		if out, err := exec.Command("ffmpeg", append([]string{"-v", "error", "-y"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	song := func(t *testing.T, path, freq, title string) {
		ffmpeg(t, "-f", "lavfi", "-i", "sine=frequency="+freq+":duration=6", "-c:a", "aac",
			"-metadata", "title="+title, "-metadata", "date=2020", path)
	}
	rescan := func(t *testing.T, s *db.Store, lib config.Library, mode SelectMode) {
		t.Helper()
		if _, err := Scan(ctx, s, lib); err != nil {
			t.Fatal(err)
		}
		if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Mode: mode}); err != nil {
			t.Fatal(err)
		}
	}
	// retag rewrites the file with another title and the same audio packets.
	retag := func(t *testing.T, path string) {
		tmp := path + ".new.m4a"
		ffmpeg(t, "-i", path, "-c", "copy", "-metadata", "title=Another and longer title", tmp)
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	later := time.Now().Add(time.Hour)

	for _, c := range []struct {
		name string
		do   func(t *testing.T, s *db.Store, lib config.Library, id, abs string) (path string)
		kept bool
	}{
		{"routine scan", func(t *testing.T, s *db.Store, lib config.Library, id, abs string) string {
			rescan(t, s, lib, SelectPending)
			return "a.m4a"
		}, true},
		{"check for damage", func(t *testing.T, s *db.Store, lib config.Library, id, abs string) string {
			rescan(t, s, lib, SelectVerify)
			return "a.m4a"
		}, true},
		{"tag edit by the server, then a scan", func(t *testing.T, s *db.Store, lib config.Library, id, abs string) string {
			retag(t, abs)
			if _, _, err := RefreshFile(ctx, s, lib, id); err != nil {
				t.Fatal(err)
			}
			rescan(t, s, lib, SelectPending)
			return "a.m4a"
		}, true},
		{"moved on disk", func(t *testing.T, s *db.Store, lib config.Library, id, abs string) string {
			if err := os.Rename(abs, filepath.Join(lib.Path, "b.m4a")); err != nil {
				t.Fatal(err)
			}
			rescan(t, s, lib, SelectPending)
			return "b.m4a"
		}, true},
		{"moved by the server", func(t *testing.T, s *db.Store, lib config.Library, id, abs string) string {
			to := filepath.Join(lib.Path, "b.m4a")
			if err := os.Rename(abs, to); err != nil {
				t.Fatal(err)
			}
			st, _ := os.Stat(to)
			if err := s.MoveFile(ctx, lib.ID, id, "b.m4a", st.Size(), st.ModTime().Unix()); err != nil {
				t.Fatal(err)
			}
			rescan(t, s, lib, SelectPending)
			return "b.m4a"
		}, true},
		{"touched", func(t *testing.T, s *db.Store, lib config.Library, id, abs string) string {
			if err := os.Chtimes(abs, later, later); err != nil {
				t.Fatal(err)
			}
			rescan(t, s, lib, SelectPending)
			return "a.m4a"
		}, true},
		{"refreshed unchanged", func(t *testing.T, s *db.Store, lib config.Library, id, abs string) string {
			if _, _, err := RefreshReplacedFile(ctx, s, lib, id); err != nil {
				t.Fatal(err)
			}
			return "a.m4a"
		}, true},
		{"replaced outside, then a scan", func(t *testing.T, s *db.Store, lib config.Library, id, abs string) string {
			song(t, abs, "880", "Song")
			os.Chtimes(abs, later, later)
			rescan(t, s, lib, SelectPending)
			return "a.m4a"
		}, false},
		{"replaced outside, then refreshed", func(t *testing.T, s *db.Store, lib config.Library, id, abs string) string {
			song(t, abs, "880", "Song")
			if _, _, err := RefreshReplacedFile(ctx, s, lib, id); err != nil {
				t.Fatal(err)
			}
			return "a.m4a"
		}, false},
		{"replaced by a file that cannot be read", func(t *testing.T, s *db.Store, lib config.Library, id, abs string) string {
			if err := os.WriteFile(abs, []byte("not audio at all"), 0o644); err != nil {
				t.Fatal(err)
			}
			rescan(t, s, lib, SelectPending)
			return "a.m4a"
		}, false},
		{"rebuild all metadata", func(t *testing.T, s *db.Store, lib config.Library, id, abs string) string {
			rescan(t, s, lib, SelectAll)
			return "a.m4a"
		}, false},
		{"cut", func(t *testing.T, s *db.Store, lib config.Library, id, abs string) string {
			if _, err := CutAudioFile(ctx, s, lib, id, audiocut.Range{Start: 1, End: 4}, false, nil); err != nil {
				t.Fatal(err)
			}
			return "a.m4a"
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, lib := loudnessLibrary(t)
			abs := filepath.Join(lib.Path, "a.m4a")
			song(t, abs, "440", "Song")
			rescan(t, s, lib, SelectPending)
			fakeMeasure(t, func(context.Context, string) (loudness.Result, error) {
				return loudness.Result{Integrated: -12.5, TruePeak: -2}, nil
			})
			if res, err := MeasureLoudness(ctx, s, lib, nil); err != nil || res.Measured != 1 {
				t.Fatalf("measuring: %+v, %v", res, err)
			}
			f, _, err := s.FileByLibraryPath(ctx, lib.ID, "a.m4a")
			if err != nil {
				t.Fatal(err)
			}
			path := c.do(t, s, lib, f.ID, abs)
			got, ok, err := s.FileByLibraryPath(ctx, lib.ID, path)
			if err != nil || !ok || got.ID != f.ID {
				t.Fatalf("record at %s: %+v, found %v, err %v", path, got, ok, err)
			}
			if (got.Loudness != nil) != c.kept {
				t.Errorf("loudness %+v, want kept = %v", got.Loudness, c.kept)
			}
		})
	}
}
