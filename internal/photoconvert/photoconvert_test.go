package photoconvert

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

func TestParseFormat(t *testing.T) {
	for in, want := range map[string]Format{
		"heic": HEIC, "HEIF": HEIC, "jpeg": JPEG, "jpg": JPEG, " JPG ": JPEG,
	} {
		got, err := ParseFormat(in)
		if err != nil || got != want {
			t.Errorf("ParseFormat(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseFormat("png"); err == nil {
		t.Error("ParseFormat(png) should fail: png is not a delivery target here")
	}
}

// A file already in the target format must never be re-encoded — that is
// pure quality loss. Both spellings of each format count.
func TestIsTarget(t *testing.T) {
	cases := []struct {
		name string
		f    Format
		want bool
	}{
		{"a.heic", HEIC, true},
		{"a.HEIF", HEIC, true},
		{"a.jpg", HEIC, false},
		{"a.cr2", HEIC, false},
		{"a.jpg", JPEG, true},
		{"a.JPEG", JPEG, true},
		{"a.heic", JPEG, false},
		{"dir.jpg/a.cr2", JPEG, false},
	}
	for _, c := range cases {
		if got := c.f.IsTarget(c.name); got != c.want {
			t.Errorf("%s.IsTarget(%q) = %v, want %v", c.f, c.name, got, c.want)
		}
	}
}

func TestTarget(t *testing.T) {
	cases := []struct{ in, want string }{
		{"2021/IMG_0001.CR2", "2021/IMG_0001.jpg"},
		{"a.b.cr2", "a.b.jpg"},
		{"noext", "noext.jpg"},
	}
	for _, c := range cases {
		if got := Target(c.in, JPEG); got != c.want {
			t.Errorf("Target(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got := Target("2021/IMG_0001.CR2", HEIC); got != "2021/IMG_0001.heic" {
		t.Errorf("Target(heic) = %q", got)
	}
}

// The encoder command lines are asserted here because the machine running
// the tests has neither tool in general, and a silently wrong flag would
// otherwise only show up as a corrupted library.
func TestBackendArgs(t *testing.T) {
	// HEIC quality is translated (see quality.go); JPEG passes through.
	got := strings.Join(vipsArgs("/l/a.cr2", "/l/a.heic", HEIC, 85), " ")
	if got != "copy /l/a.cr2 /l/a.heic[Q=49,compression=hevc]" {
		t.Errorf("vipsArgs(heic) = %q", got)
	}
	if got := strings.Join(vipsArgs("/l/a.cr2", "/l/a.jpg", JPEG, 85), " "); got != "copy /l/a.cr2 /l/a.jpg[Q=85]" {
		t.Errorf("vipsArgs(jpeg) = %q", got)
	}
	want := "/l/a.cr2 -s format heic -s formatOptions 49 --out /l/a.heic"
	if got := strings.Join(sipsArgs("/l/a.cr2", "/l/a.heic", HEIC, 85), " "); got != want {
		t.Errorf("sipsArgs(heic) = %q", got)
	}
}

// libheif turns its quality into an x265 CRF ((100-q)/2), so passing a
// perceptual 85 straight through asked for CRF 7.5 and produced a 15 MB
// file from an 18 MP RAW — bigger than most people's originals and slower
// than anything else in the app. Guard the band, not the exact numbers.
func TestEncoderQuality(t *testing.T) {
	// JPEG's scale already is the perceptual one.
	for _, q := range []int{1, 50, 85, 100} {
		if got := encoderQuality(JPEG, q); got != q {
			t.Errorf("encoderQuality(JPEG, %d) = %d, want unchanged", q, got)
		}
	}
	crf := func(q int) float64 { return (100 - float64(encoderQuality(HEIC, q))) / 2 }
	for _, c := range []struct {
		perceptual int
		wantCRFLo  float64
		wantCRFHi  float64
	}{
		{92, 21, 23}, // "High"
		{85, 25, 27}, // "Balanced" — the default
		{75, 30, 32}, // "Small"
	} {
		if got := crf(c.perceptual); got < c.wantCRFLo || got > c.wantCRFHi {
			t.Errorf("perceptual %d → CRF %.1f, want %.0f..%.0f",
				c.perceptual, got, c.wantCRFLo, c.wantCRFHi)
		}
	}
	// Monotonic, and never out of range at the extremes.
	if encoderQuality(HEIC, 100) <= encoderQuality(HEIC, 50) {
		t.Error("higher perceptual quality must mean a higher libheif quality")
	}
	for _, q := range []int{1, 100} {
		if got := encoderQuality(HEIC, q); got < 1 || got > 100 {
			t.Errorf("encoderQuality(HEIC, %d) = %d, out of range", q, got)
		}
	}
}

func TestQualityClamp(t *testing.T) {
	for in, want := range map[int]int{0: DefaultQuality, -5: DefaultQuality, 60: 60, 200: 100} {
		if got := (Options{Quality: in}).quality(); got != want {
			t.Errorf("quality(%d) = %d, want %d", in, got, want)
		}
	}
}

// fakeBackend stands in for vips/sips: it writes a marker file, so the
// whole retire/reindex sequence can be exercised with no encoder installed.
type fakeBackend struct {
	fail  bool
	calls int
}

func (f *fakeBackend) Name() string         { return "fake" }
func (f *fakeBackend) Available() bool      { return true }
func (f *fakeBackend) Supports(Format) bool { return true }
func (f *fakeBackend) Convert(_ context.Context, src, dst string, _ Format, _ int) error {
	f.calls++
	if f.fail {
		// Half-written output is exactly what a failing encoder leaves.
		os.WriteFile(dst, []byte("trunc"), 0o644)
		return errors.New("boom")
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, append([]byte("converted:"), b...), 0o644)
}

// seed builds a photo library holding one file, indexed.
func seed(t *testing.T) (*db.Store, config.Library, string) {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "2021"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "2021", "IMG_1.cr2"), []byte("raw-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib := config.Library{ID: "pics", Name: "Pics", Path: base, Type: config.MediaTypePhoto}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	f := db.File{ID: db.NewID(), Library: "pics", Path: "2021/IMG_1.cr2", Type: "photo",
		Size: 9, Mtime: 1, LastSeen: 1}
	if err := s.PutFile(ctx, f); err != nil {
		t.Fatal(err)
	}
	return s, lib, f.ID
}

// The record id must survive the conversion: collection membership lives
// only in the database, keyed by id, so a purge-and-re-add would silently
// drop the file from every collection it belonged to.
func TestConvertPreservesRecordID(t *testing.T) {
	s, lib, id := seed(t)
	ctx := context.Background()

	newRel, err := Convert(ctx, s, lib, "2021/IMG_1.cr2", Options{
		Format: JPEG, Backend: &fakeBackend{}, Warnf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if newRel != "2021/IMG_1.jpg" {
		t.Fatalf("newRel = %q", newRel)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, "2021", "IMG_1.jpg")); err != nil {
		t.Errorf("converted file missing: %v", err)
	}
	// The original is retired, not deleted: recoverable until the trash is
	// emptied, which is the only thing making a lossy action safe.
	if _, err := os.Stat(filepath.Join(lib.Path, "2021", "IMG_1.cr2")); !os.IsNotExist(err) {
		t.Errorf("original should have left the library, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, trash.Dir, "2021", "IMG_1.cr2")); err != nil {
		t.Errorf("original should be in the trash: %v", err)
	}
	// Same id, new path.
	rel, _, _, err := s.FileIdentity(ctx, id)
	if err != nil {
		t.Fatalf("FileIdentity: %v (the id must survive)", err)
	}
	if rel != "2021/IMG_1.jpg" {
		t.Errorf("stored path = %q, want 2021/IMG_1.jpg", rel)
	}
}

// A failed encode must leave the library exactly as it was — original in
// place, no truncated sibling for the next run to trip over.
func TestConvertFailureLeavesOriginal(t *testing.T) {
	s, lib, _ := seed(t)
	_, err := Convert(context.Background(), s, lib, "2021/IMG_1.cr2", Options{
		Format: JPEG, Backend: &fakeBackend{fail: true}, Warnf: func(string, ...any) {},
	})
	if err == nil {
		t.Fatal("Convert should report the encoder failure")
	}
	if _, err := os.Stat(filepath.Join(lib.Path, "2021", "IMG_1.cr2")); err != nil {
		t.Errorf("original must stay put after a failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, "2021", "IMG_1.jpg")); !os.IsNotExist(err) {
		t.Errorf("partial output must be cleaned up, stat err = %v", err)
	}
}

// An existing sibling is never overwritten: it may be an export the user
// made on purpose.
func TestConvertRefusesExistingTarget(t *testing.T) {
	s, lib, _ := seed(t)
	if err := os.WriteFile(filepath.Join(lib.Path, "2021", "IMG_1.jpg"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	b := &fakeBackend{}
	_, err := Convert(context.Background(), s, lib, "2021/IMG_1.cr2", Options{Format: JPEG, Backend: b})
	if !errors.Is(err, ErrDestExists) {
		t.Fatalf("err = %v, want ErrDestExists", err)
	}
	if b.calls != 0 {
		t.Error("the encoder must not run when the target name is taken")
	}
	got, _ := os.ReadFile(filepath.Join(lib.Path, "2021", "IMG_1.jpg"))
	if string(got) != "mine" {
		t.Errorf("existing file was clobbered: %q", got)
	}
}
