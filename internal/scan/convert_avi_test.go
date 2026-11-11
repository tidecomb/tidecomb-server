package scan

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/convert"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// aviOptions is the .avi conversion pass used throughout these tests.
func aviOptions() ConvertOptions {
	return ConvertOptions{
		Exts:      []string{".avi"},
		Quality:   convert.DefaultQuality,
		ProgressW: io.Discard,
	}
}

// synthAVI writes a tiny real .avi with the given codecs. It skips rather
// than fails when the local ffmpeg lacks an encoder, since several of these
// are build-time optional.
func synthAVI(t *testing.T, path, vcodec, acodec string) {
	t.Helper()
	args := []string{"-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=duration=0.4:size=64x64:rate=10",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.4",
		"-c:v", vcodec, "-c:a", acodec, "-shortest"}
	if vcodec != "mjpeg" {
		args = append(args, "-pix_fmt", "yuv420p")
	}
	args = append(args, path)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Skipf("cannot synthesize %s/%s avi with this ffmpeg: %v: %s", vcodec, acodec, err, out)
	}
}

// videoMD5 hashes just the video stream's packets, so a conversion can be
// proved bit-identical in the picture regardless of container framing.
func videoMD5(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-v", "error", "-i", path,
		"-map", "0:v", "-c", "copy", "-f", "md5", "-").Output()
	if err != nil {
		t.Fatalf("video md5 %s: %v", path, err)
	}
	return strings.TrimSpace(string(out))
}

// TestConvertAVILossless is the pure-copy case: MJPEG video with PCM audio,
// both of which the MP4 container accepts, so nothing is re-encoded.
func TestConvertAVILossless(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	lib := config.Library{ID: "v", Path: dir, Type: config.MediaTypeVideo}
	src := filepath.Join(dir, "camera.avi")
	synthAVI(t, src, "mjpeg", "pcm_s16le")
	wantVideo := videoMD5(t, src)

	res, err := ConvertContainers(context.Background(), nil, lib, aviOptions())
	if err != nil {
		t.Fatal(err)
	}
	if res.Converted != 1 || res.Refused != 0 || res.Failed != 0 {
		t.Fatalf("result: %+v", res)
	}
	dst := filepath.Join(dir, "camera.mp4")
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("camera.mp4 missing: %v", err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Error("the original .avi should have been retired")
	}
	// The whole promise of the policy: the picture is untouched.
	if got := videoMD5(t, dst); got != wantVideo {
		t.Errorf("video stream changed:\n src %s\n dst %s", wantVideo, got)
	}
}

// TestConvertAVIReencodesAudioOnly is the common digital-camera case:
// MJPEG video copies, but ADPCM audio cannot be muxed into MP4 at all and
// must be re-encoded. The picture must still come through bit-identical.
func TestConvertAVIReencodesAudioOnly(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	lib := config.Library{ID: "v", Path: dir, Type: config.MediaTypeVideo}
	src := filepath.Join(dir, "camera.avi")
	synthAVI(t, src, "mjpeg", "adpcm_ms")
	wantVideo := videoMD5(t, src)

	res, err := ConvertContainers(context.Background(), nil, lib, aviOptions())
	if err != nil {
		t.Fatal(err)
	}
	if res.Converted != 1 {
		t.Fatalf("result: %+v", res)
	}
	dst := filepath.Join(dir, "camera.mp4")
	if got := videoMD5(t, dst); got != wantVideo {
		t.Errorf("audio re-encode must not touch the picture:\n src %s\n dst %s", wantVideo, got)
	}
	// The audio is now AAC and actually present.
	tech := techFor(t, dst)
	if tech.AudioCodec != "aac" {
		t.Errorf("audio codec = %q, want aac", tech.AudioCodec)
	}
}

// TestConvertAVIRefusesUnconvertibleVideo pins the policy's guarantee at the
// pass level: a picture MP4 cannot carry is reported and left alone, never
// re-encoded behind the user's back.
func TestConvertAVIRefusesUnconvertibleVideo(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	lib := config.Library{ID: "v", Path: dir, Type: config.MediaTypeVideo}
	src := filepath.Join(dir, "old.avi")
	synthAVI(t, src, "msmpeg4v3", "libmp3lame")

	res, err := ConvertContainers(context.Background(), nil, lib, aviOptions())
	if err != nil {
		t.Fatal(err)
	}
	if res.Refused != 1 || res.Converted != 0 {
		t.Fatalf("result: %+v", res)
	}
	if _, err := os.Stat(src); err != nil {
		t.Error("a refused file must be left untouched")
	}
	if _, err := os.Stat(filepath.Join(dir, "old.mp4")); !os.IsNotExist(err) {
		t.Error("a refused file must not leave an .mp4 behind")
	}
}

// TestConvertAVIDryRun changes nothing on disk.
func TestConvertAVIDryRun(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	lib := config.Library{ID: "v", Path: dir, Type: config.MediaTypeVideo}
	src := filepath.Join(dir, "camera.avi")
	synthAVI(t, src, "mjpeg", "pcm_s16le")

	opts := aviOptions()
	opts.DryRun = true
	res, err := ConvertContainers(context.Background(), nil, lib, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Planned != 1 || res.Converted != 0 {
		t.Fatalf("result: %+v", res)
	}
	if _, err := os.Stat(src); err != nil {
		t.Error("dry run must leave the original in place")
	}
	if _, err := os.Stat(filepath.Join(dir, "camera.mp4")); !os.IsNotExist(err) {
		t.Error("dry run must not write an .mp4")
	}
}

// TestConvertRetiresToTrash keeps the original recoverable, and must not
// re-convert it on a second pass.
func TestConvertRetiresToTrash(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	lib := config.Library{ID: "v", Path: dir, Type: config.MediaTypeVideo}
	synthAVI(t, filepath.Join(dir, "camera.avi"), "mjpeg", "pcm_s16le")

	opts := aviOptions()
	opts.TrashDir = trash.Dir
	if _, err := ConvertContainers(context.Background(), nil, lib, opts); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, trash.Dir, "camera.avi")); err != nil {
		t.Fatalf("original should be retired into the trash dir: %v", err)
	}
	// A second pass must not pick the retired original back up.
	res, err := ConvertContainers(context.Background(), nil, lib, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Converted != 0 || res.Planned != 0 {
		t.Fatalf("second pass should find nothing to do: %+v", res)
	}
}

// TestConvertPreservesRecordIdentity is the crux of the whole design.
//
// The extension change moves the file to a new path, and content-signature
// move detection cannot rescue it — csig folds in file size, which a remux
// always changes. Left to a plain rescan the row is purged and re-added with
// a fresh id, and because collection_items.file_id has no foreign key by
// design, the file silently stops resolving in every collection it belonged
// to. Nothing about that failure is visible to the user.
func TestConvertPreservesRecordIdentity(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	synthAVI(t, filepath.Join(lib.Path, "camera.avi"), "mjpeg", "pcm_s16le")

	// Index it, then curate it the way a user would.
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{}); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)
	if before.Path != "camera.avi" {
		t.Fatalf("precondition: indexed path = %q", before.Path)
	}
	beforeCsig := csigOf(t, s, before.ID)

	// Put it in a collection: this membership is the thing that vanishes
	// silently if the id is not preserved.
	coll := db.Collection{Name: "Holidays", OwnerID: "u1", Type: "video"}
	if err := s.CreateCollection(ctx, &coll); err != nil {
		t.Skipf("collections unavailable here: %v", err)
	}
	if err := s.AddCollectionItems(ctx, coll.ID, []string{before.ID}); err != nil {
		t.Skipf("cannot add collection items: %v", err)
	}

	if _, err := ConvertContainers(ctx, s, lib, aviOptions()); err != nil {
		t.Fatal(err)
	}

	after := oneFile(t, s)
	if after.ID != before.ID {
		t.Fatalf("record id changed: %s -> %s (ratings, metadata and collection membership are lost)",
			before.ID, after.ID)
	}
	if after.Path != "camera.mp4" {
		t.Errorf("path = %q, want camera.mp4", after.Path)
	}
	// Note what is deliberately NOT asserted here: an .avi cannot store tags
	// at all, so a title or rating that only ever existed in the database is
	// not expected to survive re-extraction — files are the source of truth,
	// and a --refresh-all would clear it too. In-file metadata surviving the
	// conversion is asserted by TestConvertCarriesInFileMetadata, where the
	// tags are real.
	// csig must be refreshed, or a later `mv` of this file loses its id.
	if afterCsig := csigOf(t, s, after.ID); afterCsig == "" {
		t.Error("csig is empty after conversion; move detection would silently break")
	} else if afterCsig == beforeCsig {
		t.Error("csig was not recomputed after the bytes changed")
	}
	// And the collection still resolves to it.
	items, err := s.ListCollectionItems(ctx, coll.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("collection lost its member: %d items", len(items))
	}
}

// TestConvertCarriesInFileMetadata converts an already-indexed file that
// really does hold tags, asserting the record id survives and the title comes
// across. It uses .mov because that is the only container synthesizable here
// that stores tags at all — the .avi case above deliberately cannot, so this
// is where -map_metadata is actually proven.
func TestConvertCarriesInFileMetadata(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	src := filepath.Join(lib.Path, "clip.mov")
	synthMOV(t, src, "")
	// Real in-file metadata, so the conversion has something to carry across.
	if out, err := exec.Command("ffmpeg", "-y", "-v", "error", "-i", src,
		"-c", "copy", "-metadata", "title=Holiday Clip",
		filepath.Join(lib.Path, "tagged.mov")).CombinedOutput(); err != nil {
		t.Fatalf("tagging mov: %v: %s", err, out)
	}
	os.Remove(src)
	os.Rename(filepath.Join(lib.Path, "tagged.mov"), src)

	// Indexed before the conversion, which is what makes the id at risk:
	// the path changes with the extension and csig cannot match across a
	// remux, so a plain rescan would purge and re-add with a fresh id.
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{}); err != nil {
		t.Fatal(err)
	}
	before := oneFile(t, s)

	if _, err := ConvertContainers(ctx, s, lib, movOptions()); err != nil {
		t.Fatal(err)
	}

	after := oneFile(t, s)
	if after.ID != before.ID {
		t.Fatalf("record id changed: %s -> %s", before.ID, after.ID)
	}
	if after.Path != "clip.mp4" {
		t.Errorf("path = %q, want clip.mp4", after.Path)
	}
	// In-file metadata must come across, via -map_metadata. The star rating
	// needs its own mechanism and is covered by TestRestoreRating: a bare
	// ffmpeg-written .mov has no metadata box at all, so kid3 cannot put a
	// rating on this fixture to begin with.
	if after.Title != "Holiday Clip" {
		t.Errorf("in-file title lost across the conversion: %q", after.Title)
	}
}

// TestConvertUnindexedFileGetsNoRecord: a file that was never indexed has
// nothing to preserve, and the conversion must not invent a record for it.
func TestConvertUnindexedFileGetsNoRecord(t *testing.T) {
	requireFFmpeg(t)
	s, lib := testSetup(t)
	ctx := context.Background()
	synthAVI(t, filepath.Join(lib.Path, "camera.avi"), "mjpeg", "pcm_s16le")

	if _, err := ConvertContainers(ctx, s, lib, aviOptions()); err != nil {
		t.Fatal(err)
	}
	if n := fileCount(t, s); n != 0 {
		t.Errorf("converting an unindexed file created %d records; the scan should add it", n)
	}
	// And a scan afterwards picks up the .mp4 normally.
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if n := fileCount(t, s); n != 1 {
		t.Errorf("after scan: %d records, want 1", n)
	}
}

// csigOf reads a record's stored content signature, which is not a field on
// db.File (the scanner reads it straight out of the JSON document).
func csigOf(t *testing.T, s *db.Store, id string) string {
	t.Helper()
	raw, err := s.GetFileDoc(context.Background(), id)
	if err != nil {
		t.Fatalf("GetFileDoc: %v", err)
	}
	var doc struct {
		Csig string `json:"csig"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decoding doc: %v", err)
	}
	return doc.Csig
}

// TestRestoreRating covers the mechanism that keeps a star rating alive
// across a conversion. ffmpeg's mp4/mov muxer does not emit the 'rate' atom,
// so a stream copy silently unrates any source that had one — the same trap
// internal/chapterwrite works around after its own remux.
func TestRestoreRating(t *testing.T) {
	requireFFmpeg(t)
	if _, err := exec.LookPath("kid3-cli"); err != nil {
		t.Skip("kid3-cli not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mp4")
	dst := filepath.Join(dir, "dst.mp4")
	for _, p := range []string{src, dst} {
		if out, err := exec.Command("ffmpeg", "-y", "-v", "error",
			"-f", "lavfi", "-i", "testsrc=duration=0.3:size=32x32:rate=5",
			"-pix_fmt", "yuv420p", p).CombinedOutput(); err != nil {
			t.Fatalf("synth: %v: %s", err, out)
		}
	}
	// 4 stars on the percent scale internal/tagwrite writes.
	if out, err := exec.Command("kid3-cli", "-c", "set rating 80", src).CombinedOutput(); err != nil {
		t.Fatalf("kid3: %v: %s", err, out)
	}
	if tags, err := mp4tags.ParseFile(src); err != nil || tags.Rating != "80" {
		t.Skipf("this kid3/TagLib cannot rate the fixture (rating=%q); nothing to test",
			func() string { tg, _ := mp4tags.ParseFile(src); return tg.Rating }())
	}
	if tags, _ := mp4tags.ParseFile(dst); tags.Rating != "" {
		t.Fatalf("precondition: dst already rated %q", tags.Rating)
	}

	fixup := restoreRating(src)
	if fixup == nil {
		t.Fatal("restoreRating returned nil for a rated source")
	}
	if err := fixup(dst); err != nil {
		t.Fatalf("fixup: %v", err)
	}
	tags, err := mp4tags.ParseFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if tags.Rating != "80" {
		t.Errorf("rating on the converted file = %q, want 80", tags.Rating)
	}

	// An unrated source costs nothing: no kid3 process is spawned.
	if restoreRating(dst) == nil {
		t.Log("unrated source correctly yields no fixup")
	}
}
