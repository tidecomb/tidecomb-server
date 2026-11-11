package tagnormalize

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// TestNormalizeKeysFile synthesizes a QuickTime keys-format MP4 (as ffmpeg
// writes it with -movflags use_metadata_tags), normalizes it, and confirms it
// becomes iTunes-readable. Requires ffmpeg.
func TestNormalizeKeysFile(t *testing.T) {
	if !Available() {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	base := filepath.Join(dir, "base.mp4")
	gen := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=d=1:s=64x64", "-pix_fmt", "yuv420p", base)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth: %v: %s", err, out)
	}
	keys := filepath.Join(dir, "keys.mp4")
	tag := exec.Command("ffmpeg", "-v", "error", "-i", base, "-c", "copy",
		"-movflags", "use_metadata_tags",
		"-metadata", "title=Example Title",
		"-metadata", "genre=Documentary",
		"-metadata", "date=2021", keys)
	if out, err := tag.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg tag: %v: %s", err, out)
	}

	// Precondition: the synthesized file is keys-format and its tags are
	// invisible to the name-keyed reader.
	if f, err := mp4tags.MetaFormat(keys); err != nil || f != mp4tags.FormatKeys {
		t.Fatalf("precondition: format = %v (err %v), want keys", f, err)
	}
	if tags, _ := mp4tags.ParseFile(keys); tags.Title != "" {
		t.Fatalf("precondition: title readable before normalize = %q", tags.Title)
	}
	if need, err := NeedsNormalize(keys); err != nil || !need {
		t.Fatalf("NeedsNormalize = %v (err %v), want true", need, err)
	}

	changed, err := Normalize(keys)
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if !changed {
		t.Fatal("Normalize reported no change on a keys file")
	}

	// After normalizing: standard iTunes format, fields readable, and the
	// date carried over (the field the exiftool approach dropped).
	if f, err := mp4tags.MetaFormat(keys); err != nil || f != mp4tags.FormatITunes {
		t.Errorf("post-normalize format = %v (err %v), want itunes", f, err)
	}
	tags, err := mp4tags.ParseFile(keys)
	if err != nil {
		t.Fatalf("ParseFile after normalize: %v", err)
	}
	if tags.Title != "Example Title" {
		t.Errorf("title = %q, want %q", tags.Title, "Example Title")
	}
	if tags.Genre != "Documentary" {
		t.Errorf("genre = %q, want %q", tags.Genre, "Documentary")
	}
	if tags.Date != "2021" {
		t.Errorf("date = %q, want %q", tags.Date, "2021")
	}

	// Idempotent: a second call is a no-op.
	if changed, err := Normalize(keys); err != nil || changed {
		t.Errorf("second Normalize: changed=%v err=%v, want false/nil", changed, err)
	}
}

// TestNormalizeHybridFile covers a hybrid file — udta/meta handler 'mdta' but
// the ilst also carries named atoms (as produced by a kid3 edit of a keys
// file). Older TagLib refuses to write such a file in place, so it must be
// normalized to a plain 'mdir' handler; the authoritative named value must be
// preserved, and a keys-only field ffmpeg recovers must survive too. Requires
// ffmpeg and kid3.
func TestNormalizeHybridFile(t *testing.T) {
	if !Available() || !tagwrite.Available() {
		t.Skip("ffmpeg or kid3-cli not installed")
	}
	dir := t.TempDir()
	base := filepath.Join(dir, "base.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=d=1:s=64x64", "-pix_fmt", "yuv420p", base).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth: %v: %s", err, out)
	}
	// A keys-format file with a genre in the keys table.
	hyb := filepath.Join(dir, "hyb.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-i", base, "-c", "copy",
		"-movflags", "use_metadata_tags",
		"-metadata", "genre=Keys Genre", hyb).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg tag: %v: %s", err, out)
	}
	// A kid3 edit adds a NAMED genre atom, turning it into a hybrid (mdta
	// handler + named ©gen). Skip if the local TagLib cannot author the named
	// atom on an mdta file (the very bug this normalization works around).
	if out, err := exec.Command("kid3-cli", "-c", `set "genre" "Edited Genre"`, hyb).CombinedOutput(); err != nil {
		t.Fatalf("kid3 edit: %v: %s", err, out)
	}
	f, err := mp4tags.MetaFormat(hyb)
	if err != nil {
		t.Fatalf("MetaFormat: %v", err)
	}
	if f != mp4tags.FormatHybrid {
		t.Skipf("could not synthesize a hybrid (format=%v); local TagLib may not author named atoms on mdta", f)
	}
	// Precondition: mp4tags reads the named genre the kid3 edit wrote.
	if tags, _ := mp4tags.ParseFile(hyb); tags.Genre != "Edited Genre" {
		t.Fatalf("precondition genre = %q, want 'Edited Genre'", tags.Genre)
	}

	changed, err := Normalize(hyb)
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if !changed {
		t.Fatal("Normalize reported no change on a hybrid file")
	}
	// After normalizing: a plain 'mdir' file any TagLib can edit.
	if f, err := mp4tags.MetaFormat(hyb); err != nil || f != mp4tags.FormatITunes {
		t.Errorf("post-normalize format = %v (err %v), want itunes", f, err)
	}
	tags, err := mp4tags.ParseFile(hyb)
	if err != nil {
		t.Fatalf("ParseFile after normalize: %v", err)
	}
	// The edited (named) genre is preserved, not overwritten by the stale
	// keys-table 'Keys Genre' that ffmpeg would otherwise re-derive.
	if tags.Genre != "Edited Genre" {
		t.Errorf("genre = %q, want %q (named value must win)", tags.Genre, "Edited Genre")
	}
	// Idempotent: the normalized file no longer needs normalizing.
	if changed, err := Normalize(hyb); err != nil || changed {
		t.Errorf("second Normalize: changed=%v err=%v, want false/nil", changed, err)
	}
}

// TestCanonicalizeITunesFile covers the edit-time fallback for a file that
// already reads as standard iTunes ('mdir') — Normalize leaves it alone, but
// Canonicalize re-lays the container (for TagLib versions that reject how some
// old ffmpeg wrote it) while preserving the named values. Requires ffmpeg and
// kid3.
func TestCanonicalizeITunesFile(t *testing.T) {
	if !Available() || !tagwrite.Available() {
		t.Skip("ffmpeg or kid3-cli not installed")
	}
	dir := t.TempDir()
	base := filepath.Join(dir, "base.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=d=1:s=64x64", "-pix_fmt", "yuv420p", base).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth: %v: %s", err, out)
	}
	// ffmpeg's default mov muxer writes a standard 'mdir' named ilst.
	itunes := filepath.Join(dir, "itunes.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-i", base, "-c", "copy",
		"-metadata", "genre=Doc",
		"-metadata", "artist=Someone", itunes).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg tag: %v: %s", err, out)
	}
	// Precondition: standard iTunes, and Normalize (keys/hybrid only) is a no-op.
	if f, err := mp4tags.MetaFormat(itunes); err != nil || f != mp4tags.FormatITunes {
		t.Fatalf("precondition format = %v (err %v), want itunes", f, err)
	}
	if changed, err := Normalize(itunes); err != nil || changed {
		t.Fatalf("Normalize on iTunes file: changed=%v err=%v, want false/nil", changed, err)
	}

	changed, err := Canonicalize(itunes)
	if err != nil {
		t.Fatalf("Canonicalize: %v", err)
	}
	if !changed {
		t.Fatal("Canonicalize reported no change on an iTunes file")
	}
	// Still standard iTunes, and the named values are preserved.
	if f, err := mp4tags.MetaFormat(itunes); err != nil || f != mp4tags.FormatITunes {
		t.Errorf("post-canonicalize format = %v (err %v), want itunes", f, err)
	}
	tags, err := mp4tags.ParseFile(itunes)
	if err != nil {
		t.Fatalf("ParseFile after canonicalize: %v", err)
	}
	if tags.Genre != "Doc" || tags.Artist != "Someone" {
		t.Errorf("tags = %+v, want genre 'Doc', artist 'Someone'", tags)
	}
}

// TestRecreateNoMetadataFile synthesizes a genuinely metadata-box-free MP4
// (via -map_metadata -1, the way a camera-native .MOV with no udta/meta box
// at all reads — observed on real Canon footage, not just a synthetic
// corner case), confirms Normalize and Canonicalize are both no-ops on it
// (neither targets FormatNone), and that Recreate gives it a writable
// standard iTunes box. Requires ffmpeg.
func TestRecreateNoMetadataFile(t *testing.T) {
	if !Available() {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	bare := filepath.Join(dir, "bare.mov")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=d=1:s=64x64", "-pix_fmt", "yuv420p",
		"-map_metadata", "-1", bare).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth: %v: %s", err, out)
	}

	// Precondition: no metadata box at all, and neither existing remedy
	// touches it.
	if f, err := mp4tags.MetaFormat(bare); err != nil || f != mp4tags.FormatNone {
		t.Fatalf("precondition: format = %v (err %v), want none", f, err)
	}
	if changed, err := Normalize(bare); err != nil || changed {
		t.Fatalf("Normalize on a FormatNone file: changed=%v err=%v, want false/nil", changed, err)
	}
	if !Available() || !tagwrite.Available() {
		// Canonicalize no-ops without kid3 anyway; skip the assertion rather
		// than the whole test, since Recreate itself needs only ffmpeg.
	} else if changed, err := Canonicalize(bare); err != nil || changed {
		t.Fatalf("Canonicalize on a FormatNone file: changed=%v err=%v, want false/nil", changed, err)
	}

	changed, err := Recreate(bare)
	if err != nil {
		t.Fatalf("Recreate: %v", err)
	}
	if !changed {
		t.Fatal("Recreate reported no change on a FormatNone file")
	}
	if f, err := mp4tags.MetaFormat(bare); err != nil || f != mp4tags.FormatITunes {
		t.Errorf("post-recreate format = %v (err %v), want itunes", f, err)
	}

	// Idempotent: a second call is a no-op (the file is no longer FormatNone).
	if changed, err := Recreate(bare); err != nil || changed {
		t.Errorf("second Recreate: changed=%v err=%v, want false/nil", changed, err)
	}
}

func TestNormalizeAlreadyStandard(t *testing.T) {
	// A plain file with no udta/meta metadata never needs normalizing.
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain.mp4")
	// Minimal ftyp-only file (not a valid movie, but MetaFormat only reads
	// box headers).
	if err := os.WriteFile(plain, []byte{0, 0, 0, 0x10, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0}, 0o644); err != nil {
		t.Fatal(err)
	}
	if need, err := NeedsNormalize(plain); err != nil || need {
		t.Errorf("NeedsNormalize on plain file = %v (err %v), want false", need, err)
	}
	if changed, err := Normalize(plain); err != nil || changed {
		t.Errorf("Normalize on plain file: changed=%v err=%v, want false/nil", changed, err)
	}
}
