package transcribe

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
	"github.com/tidecomb/tidecomb-server/internal/whisper"
)

func testSetup(t *testing.T) (*db.Store, config.Library) {
	t.Helper()
	s := mtest.Store(t)
	lib := config.Library{
		ID: "test", Name: "Test", Path: t.TempDir(),
		Type: config.MediaTypeVideo,
	}
	if err := s.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	return s, lib
}

// modelForTest mirrors internal/whisper's: no fixture is committed for a
// model that runs to 141 MiB, so these tests run where one is installed
// and skip everywhere else.
func modelForTest(t *testing.T) Options {
	t.Helper()
	opt := Options{
		DataDir:       os.Getenv("TIDECOMB_DATA_DIR"),
		ModelOverride: os.Getenv("TIDECOMB_TEST_WHISPER_MODEL"),
	}
	if !Ready(opt) {
		t.Skip("whisper-cli and a model are needed; set TIDECOMB_TEST_WHISPER_MODEL")
	}
	return opt
}

func requireTools(t *testing.T) {
	t.Helper()
	for _, b := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not installed", b)
		}
	}
}

// speechMP4 writes a clip with real spoken words into the library. `say`
// is macOS-only, so elsewhere this falls back to a silent clip — which
// still exercises every step except the words themselves.
func speechMP4(t *testing.T, dir, rel string) string {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	audio := filepath.Join(t.TempDir(), "a.aiff")
	if err := exec.Command("say", "-o", audio,
		"The quick brown fox jumps over the lazy dog.").Run(); err != nil {
		// No `say`: a tone still drives decode, whisper and the re-index.
		cmd := exec.Command("ffmpeg", "-v", "error", "-y",
			"-f", "lavfi", "-i", "color=c=navy:s=160x120:r=5",
			"-f", "lavfi", "-i", "sine=f=440:r=16000",
			"-t", "3", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", path)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("building fixture: %v: %s", err, out)
		}
		return path
	}
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=navy:s=160x120:r=5",
		"-i", audio, "-shortest",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building fixture: %v: %s", err, out)
	}
	return path
}

// record is the indexed state this operation must keep consistent.
type record struct {
	id          string
	size, mtime int64
	csig        string
}

func recordFor(t *testing.T, s *db.Store, id string) record {
	t.Helper()
	_, mtime, size, err := s.FileIdentity(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := s.GetFileDoc(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Csig string `json:"csig"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return record{id: id, size: size, mtime: mtime, csig: doc.Csig}
}

func indexOne(t *testing.T, s *db.Store, lib config.Library, rel string) record {
	t.Helper()
	if _, err := scan.Scan(context.Background(), s, lib); err != nil {
		t.Fatal(err)
	}
	id, ok, err := s.FileIDByPath(context.Background(), lib.ID, rel)
	if err != nil || !ok {
		t.Fatalf("fixture was not indexed: ok=%v err=%v", ok, err)
	}
	return recordFor(t, s, id)
}

// TestRunReindexesInTheSameOperation is the invariant this package exists
// for. A transcript rewrites the file, so size, mtime and csig all change;
// if the record is not re-stated the file reads as new to the next scan,
// and a later move of it loses the record id along with every collection
// membership keyed on that id.
func TestRunReindexesInTheSameOperation(t *testing.T) {
	requireTools(t)
	opt := modelForTest(t)
	s, lib := testSetup(t)
	speechMP4(t, lib.Path, "clip.mp4")
	before := indexOne(t, s, lib, "clip.mp4")

	// A same-second mtime would make the comparison below vacuous.
	time.Sleep(1100 * time.Millisecond)

	res, err := Run(context.Background(), s, lib, before.id, opt)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Written {
		t.Skip("nothing was transcribed from this fixture; the re-index has nothing to prove")
	}

	after := recordFor(t, s, before.id)
	if after.id != before.id {
		t.Fatal("the record id changed; every collection membership keyed on it would be lost")
	}
	if after.size == before.size {
		t.Errorf("size is still %d after the file was rewritten", after.size)
	}
	if after.mtime == before.mtime {
		t.Errorf("mtime is still %d after the file was rewritten", after.mtime)
	}
	if after.csig == "" || after.csig == before.csig {
		t.Errorf("csig is %q (was %q); a stale csig makes a later mv lose the record", after.csig, before.csig)
	}

	// And the record must now agree with the bytes on disk, which is the
	// point of re-stating it: otherwise the next scan re-extracts forever.
	st, err := os.Stat(filepath.Join(lib.Path, "clip.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if after.size != st.Size() || after.mtime != st.ModTime().Unix() {
		t.Errorf("record says size=%d mtime=%d; disk says size=%d mtime=%d",
			after.size, after.mtime, st.Size(), st.ModTime().Unix())
	}
}

// TestRunLeavesNoRescanWork proves the re-index actually settled: a scan
// immediately afterwards must see the file as unchanged, not as modified.
// This is what a stale record would break, and it is invisible to any test
// that only inspects the row.
func TestRunLeavesNoRescanWork(t *testing.T) {
	requireTools(t)
	opt := modelForTest(t)
	s, lib := testSetup(t)
	speechMP4(t, lib.Path, "clip.mp4")
	rec := indexOne(t, s, lib, "clip.mp4")
	time.Sleep(1100 * time.Millisecond)

	res, err := Run(context.Background(), s, lib, rec.id, opt)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Written {
		t.Skip("nothing transcribed")
	}

	out, err := scan.Scan(context.Background(), s, lib)
	if err != nil {
		t.Fatal(err)
	}
	if out.Updated != 0 || out.Added != 0 || out.Purged != 0 {
		t.Errorf("the scan after a transcribe saw work to do: %+v", out)
	}
	if out.Unchanged != 1 {
		t.Errorf("unchanged = %d, want 1 — the record does not match the file", out.Unchanged)
	}
}

// TestRunWritesTheTrack: the transcript really is in the file afterwards,
// marked as ours.
func TestRunWritesTheTrack(t *testing.T) {
	requireTools(t)
	opt := modelForTest(t)
	s, lib := testSetup(t)
	path := speechMP4(t, lib.Path, "clip.mp4")
	rec := indexOne(t, s, lib, "clip.mp4")

	res, err := Run(context.Background(), s, lib, rec.id, opt)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Written {
		t.Skip("nothing transcribed")
	}
	tech, err := mediainfo.Probe(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(tech.Subtitles) != 1 {
		t.Fatalf("got %d subtitle tracks, want 1", len(tech.Subtitles))
	}
	if tech.Subtitles[0].Handler != subwrite.HandlerName {
		t.Errorf("handler = %q, want %q", tech.Subtitles[0].Handler, subwrite.HandlerName)
	}
	if res.Language == "" {
		t.Error("no language reported")
	}
	if tech.VideoCodec == "" || tech.AudioCodec == "" {
		t.Errorf("a stream was lost: video=%q audio=%q", tech.VideoCodec, tech.AudioCodec)
	}
}

func TestRunRefusesUnsupportedContainer(t *testing.T) {
	requireTools(t)
	opt := modelForTest(t)
	s, lib := testSetup(t)
	// .mkv is admitted by the scanner but cannot carry mov_text.
	if err := os.WriteFile(filepath.Join(lib.Path, "clip.mkv"), []byte("xx"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := scan.Scan(context.Background(), s, lib); err != nil {
		t.Fatal(err)
	}
	id, ok, err := s.FileIDByPath(context.Background(), lib.ID, "clip.mkv")
	if err != nil || !ok {
		t.Skip("mkv fixture was not indexed")
	}
	_, err = Run(context.Background(), s, lib, id, opt)
	if !errors.Is(err, subwrite.ErrUnsupportedContainer) {
		t.Fatalf("err = %v, want ErrUnsupportedContainer", err)
	}
	if !strings.Contains(err.Error(), "tidecomb convert") {
		t.Errorf("refusal does not name the remedy: %v", err)
	}
}

// TestRunRefusesOfflineLibrary: an unmounted volume must never be written
// into. Files created in a bare mount point vanish behind the real data
// when it returns.
func TestRunRefusesOfflineLibrary(t *testing.T) {
	requireTools(t)
	opt := modelForTest(t)
	s, lib := testSetup(t)
	speechMP4(t, lib.Path, "clip.mp4")
	rec := indexOne(t, s, lib, "clip.mp4")

	offline := lib
	offline.Path = filepath.Join(t.TempDir(), "not-mounted")
	if _, err := Run(context.Background(), s, offline, rec.id, opt); !errors.Is(err, ErrLibraryOffline) {
		t.Fatalf("err = %v, want ErrLibraryOffline", err)
	}
}

// TestRunWithoutModel reports a deployment state, not a fault, and says
// which half is missing.
func TestRunWithoutModel(t *testing.T) {
	s, lib := testSetup(t)
	if !whisper.Available() {
		t.Skip("whisper-cli not installed")
	}
	_, err := Run(context.Background(), s, lib, "nonexistent", Options{})
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("err = %v, want ErrNotReady", err)
	}
	if !errors.Is(err, whisper.ErrNoModel) {
		t.Errorf("err does not say which half is missing: %v", err)
	}
}

func TestSupported(t *testing.T) {
	if !Supported("a/b/clip.mp4") {
		t.Error(".mp4 should be supported")
	}
	if Supported("a/b/clip.mkv") {
		t.Error(".mkv should not be supported")
	}
}
