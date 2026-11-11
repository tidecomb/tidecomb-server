package subwrite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

func requireFFmpeg(t *testing.T) {
	t.Helper()
	if !Available() {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
}

// sampleMP4 builds a tiny video+audio MP4 to mux into.
func sampleMP4(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=navy:s=160x120:r=5",
		"-f", "lavfi", "-i", "sine=f=440:r=16000",
		"-t", "4", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building fixture: %v: %s", err, out)
	}
	return path
}

// addForeignSubs muxes a subtitle track *without* our handler marker —
// standing in for one the user supplied.
func addForeignSubs(t *testing.T, path string) {
	t.Helper()
	srt := filepath.Join(filepath.Dir(path), "theirs.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:02,000\nTheirs.\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := path + ".tmp.mp4"
	cmd := exec.Command("ffmpeg", "-v", "error", "-y", "-i", path, "-i", srt,
		"-map", "0", "-map", "1", "-c", "copy", "-c:s", "mov_text", out)
	if o, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("adding foreign subs: %v: %s", err, o)
	}
	if err := os.Rename(out, path); err != nil {
		t.Fatal(err)
	}
}

// addFourForeignTracks mirrors the real four-track fixture finding 2 is
// built around (185cda721478f9f574f1c16f: deu, eng, spa, fra — all
// foreign): four subtitle streams, none carrying HandlerName, each a
// different language.
func addFourForeignTracks(t *testing.T, path string) {
	t.Helper()
	dir := filepath.Dir(path)
	langs := []string{"deu", "eng", "spa", "fra"}
	inputArgs := []string{"-v", "error", "-y", "-i", path}
	mapArgs := []string{"-map", "0"}
	for i, lang := range langs {
		srt := filepath.Join(dir, lang+".srt")
		text := strings.ToUpper(lang) + " cue."
		if err := os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:02,000\n"+text+"\n\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		inputArgs = append(inputArgs, "-i", srt)
		mapArgs = append(mapArgs, "-map", strconv.Itoa(i+1))
		mapArgs = append(mapArgs, fmt.Sprintf("-metadata:s:s:%d", i), "language="+lang)
	}
	out := path + ".tmp.mp4"
	args := append(inputArgs, mapArgs...)
	args = append(args, "-c", "copy", "-c:s", "mov_text", out)
	cmd := exec.Command("ffmpeg", args...)
	if o, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("adding four foreign tracks: %v: %s", err, o)
	}
	if err := os.Rename(out, path); err != nil {
		t.Fatal(err)
	}
}

func subsOf(t *testing.T, path string) []mediainfo.SubtitleStream {
	t.Helper()
	tech, err := mediainfo.Probe(path)
	if err != nil {
		t.Fatal(err)
	}
	return tech.Subtitles
}

func twoCues() []Cue {
	return []Cue{
		{Start: 0, End: 2 * time.Second, Text: "The quick brown fox."},
		{Start: 2 * time.Second, End: 4 * time.Second, Text: "Jumps over the lazy dog."},
	}
}

func TestWriteAddsMarkedTrack(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")

	if err := Write(context.Background(), path, twoCues(), Options{Language: "en"}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	subs := subsOf(t, path)
	if len(subs) != 1 {
		t.Fatalf("got %d subtitle streams, want 1", len(subs))
	}
	if subs[0].Codec != "mov_text" {
		t.Errorf("codec = %q, want mov_text", subs[0].Codec)
	}
	// The marker is what makes re-transcription and the never-overwrite
	// rule work at all.
	if subs[0].Handler != HandlerName {
		t.Errorf("handler = %q, want %q", subs[0].Handler, HandlerName)
	}
	// ⚠️ "en" must have become "eng": ffmpeg silently drops a two-letter
	// code, so a regression here is invisible except through this check.
	if subs[0].Language != "eng" {
		t.Errorf("language = %q, want eng", subs[0].Language)
	}

	// Video and audio must survive the remux.
	tech, err := mediainfo.Probe(path)
	if err != nil {
		t.Fatal(err)
	}
	if tech.VideoCodec == "" || tech.AudioCodec == "" {
		t.Errorf("a stream was lost: video=%q audio=%q", tech.VideoCodec, tech.AudioCodec)
	}
	// No temp files left beside the destination.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

// TestWriteReplacesOurOwnTrack is re-transcription: a second run must
// replace, not accumulate.
func TestWriteReplacesOurOwnTrack(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")

	if err := Write(context.Background(), path, twoCues(), Options{Language: "en"}); err != nil {
		t.Fatalf("first Write: %v", err)
	}
	second := []Cue{{Start: 0, End: 3 * time.Second, Text: "Completely different."}}
	if err := Write(context.Background(), path, second, Options{Language: "fr"}); err != nil {
		t.Fatalf("second Write: %v", err)
	}

	subs := subsOf(t, path)
	if len(subs) != 1 {
		t.Fatalf("got %d subtitle streams after re-transcribing, want 1", len(subs))
	}
	if subs[0].Language != "fra" {
		t.Errorf("language = %q, want fra — the second write's language did not take", subs[0].Language)
	}
}

// TestWriteRefusesForeignSubtitles is the invariant that matters most: a
// user's own subtitles are their data and must never be replaced.
func TestWriteRefusesForeignSubtitles(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")
	addForeignSubs(t, path)

	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	err = Write(context.Background(), path, twoCues(), Options{Language: "en"})
	if !errors.Is(err, ErrForeignSubtitles) {
		t.Fatalf("err = %v, want ErrForeignSubtitles", err)
	}
	// Refused means untouched, not "refused after rewriting".
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Error("the file was modified despite the refusal")
	}
	if subs := subsOf(t, path); len(subs) != 1 || subs[0].Handler == HandlerName {
		t.Errorf("the user's track was disturbed: %+v", subs)
	}
}

func TestWriteRefusesUnsupportedContainer(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clip.mkv")
	if err := os.WriteFile(path, []byte("not really a matroska"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Write(context.Background(), path, twoCues(), Options{})
	if !errors.Is(err, ErrUnsupportedContainer) {
		t.Fatalf("err = %v, want ErrUnsupportedContainer", err)
	}
	// The refusal should name the remedy, not just the limitation.
	if !strings.Contains(err.Error(), "tidecomb convert") {
		t.Errorf("refusal does not name the remedy: %v", err)
	}
}

func TestWriteRefusesEmptyTranscript(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clip.mp4")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Write(context.Background(), path, nil, Options{}); !errors.Is(err, ErrNoCues) {
		t.Fatalf("err = %v, want ErrNoCues", err)
	}
	// Cues that are all blank amount to the same thing.
	blank := []Cue{{Start: 0, End: time.Second, Text: "   "}}
	if err := Write(context.Background(), path, blank, Options{}); !errors.Is(err, ErrNoCues) {
		t.Fatalf("blank cues: err = %v, want ErrNoCues", err)
	}
}

func TestSupported(t *testing.T) {
	for _, ext := range []string{".mp4", ".M4V", ".mov", ".m4a", ".m4b"} {
		if !Supported("clip" + ext) {
			t.Errorf("%s should be supported", ext)
		}
	}
	for _, ext := range []string{".mkv", ".avi", ".wmv", ".mp3", ".flac", ".webm", ""} {
		if Supported("clip" + ext) {
			t.Errorf("%s should not be supported", ext)
		}
	}
}

// TestMovLanguage covers the mapping whose absence would silently drop
// every transcript's language.
func TestMovLanguage(t *testing.T) {
	cases := map[string]string{
		"en": "eng", "fr": "fra", "de": "deu", "es": "spa", "ja": "jpn",
		"zh": "zho", "ru": "rus", "ko": "kor", "pt": "por", "nl": "nld",
		"jw":   "jav", // whisper's deprecated spelling of Javanese
		"haw":  "haw", // already three-letter in whisper
		"yue":  "yue", // ditto
		"EN":   "eng", // case-insensitive
		" en ": "eng",
		"":     UnknownLanguage,
		"zz":   UnknownLanguage, // unknown two-letter
		"qqq":  "qqq",           // unknown three-letter passes through
	}
	for in, want := range cases {
		if got := MovLanguage(in); got != want {
			t.Errorf("MovLanguage(%q) = %q, want %q", in, got, want)
		}
	}
	// Every entry must map to something the mov muxer will actually keep,
	// which means exactly three letters.
	for k, v := range movLang {
		if len(v) != 3 {
			t.Errorf("movLang[%q] = %q, which is not a three-letter code", k, v)
		}
	}
	if len(movLang) != 100 {
		t.Errorf("movLang has %d entries; whisper supports 100 languages", len(movLang))
	}
}

func TestSRTFormatting(t *testing.T) {
	dir := t.TempDir()
	doc := RenderSRT([]Cue{
		{Start: 3661*time.Second + 250*time.Millisecond, End: 3663 * time.Second, Text: "Late cue."},
		{Start: 0, End: 2 * time.Second, Text: "First\n\nsecond line"},
		{Start: 5 * time.Second, End: 0, Text: "Zero length"},
	})
	if doc == "" {
		t.Fatal("RenderSRT returned nothing")
	}
	path, err := writeTemp(dir, doc)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	got := doc

	// Cues are renumbered in time order, not input order.
	if !strings.HasPrefix(got, "1\n00:00:00,000 --> 00:00:02,000\n") {
		t.Errorf("first cue is not the earliest one:\n%s", got)
	}
	// An hour-plus offset must format correctly.
	if !strings.Contains(got, "01:01:01,250 --> 01:01:03,000") {
		t.Errorf("hour offset mis-formatted:\n%s", got)
	}
	// A blank line inside cue text would split the cue and shift every
	// later index — it must be collapsed.
	if strings.Contains(got, "First\n\nsecond") {
		t.Errorf("blank line inside a cue survived:\n%s", got)
	}
	// A zero-length cue keeps its words rather than being dropped.
	if !strings.Contains(got, "Zero length") {
		t.Errorf("zero-length cue was dropped:\n%s", got)
	}
	if !strings.Contains(got, "00:00:05,000 --> 00:00:05,100") {
		t.Errorf("zero-length cue did not get a minimum span:\n%s", got)
	}
	// The dot-prefix keeps an orphan out of the scan walk.
	if !strings.HasPrefix(filepath.Base(path), ".") {
		t.Errorf("temp SRT %q is not dot-prefixed", filepath.Base(path))
	}
}

func TestCleanTextNeutralisesArrow(t *testing.T) {
	if got := cleanText("a --> b"); strings.Contains(got, "-->") {
		t.Errorf("cleanText left an SRT timing arrow in cue text: %q", got)
	}
}

// TestWritePreservesRating is the trap internal/chapterwrite documents and
// remux.Spec grew a Fixup hook for: ffmpeg's mov muxer drops the 'rate'
// atom, so without the Fixup a transcript would silently cost the user
// their star rating.
func TestWritePreservesRating(t *testing.T) {
	requireFFmpeg(t)
	if !tagwrite.Available() {
		t.Skip("kid3-cli not installed")
	}
	dir := t.TempDir()
	path := sampleMP4(t, dir, "rated.mp4")

	five := 5
	if err := tagwrite.Write(path, tagwrite.Fields{Rating: &five}); err != nil {
		t.Fatalf("setting the rating: %v", err)
	}
	before := ratingOf(t, path)
	if before == 0 {
		t.Skip("could not establish a rating to preserve")
	}

	if err := Write(context.Background(), path, twoCues(), Options{Language: "en"}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := ratingOf(t, path); got != before {
		t.Errorf("rating = %d after muxing a transcript, want %d — the Fixup did not run", got, before)
	}
}

// TestWriteTrackFourTrackRoundTrip is the regression finding 2 exists to
// prevent: editing one language of a multi-track file must not destroy
// the others. Modelled on the real four-track fixture
// (185cda721478f9f574f1c16f: deu, eng, spa, fra, all foreign).
func TestWriteTrackFourTrackRoundTrip(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")
	addFourForeignTracks(t, path)

	before := subsOf(t, path)
	if len(before) != 4 {
		t.Fatalf("fixture has %d subtitle tracks, want 4", len(before))
	}

	// Edit track 1 (eng) — replace its cues, with an explicit opt-in since
	// it is a foreign track.
	err := WriteTrack(context.Background(), path, 1, twoCues(), EditOptions{AllowForeign: true})
	if err != nil {
		t.Fatalf("WriteTrack: %v", err)
	}

	after := subsOf(t, path)
	if len(after) != 4 {
		t.Fatalf("got %d subtitle tracks after editing one, want 4 — a sibling was destroyed", len(after))
	}
	gotLangs := map[string]bool{}
	for _, s := range after {
		gotLangs[s.Language] = true
	}
	for _, want := range []string{"deu", "eng", "spa", "fra"} {
		if !gotLangs[want] {
			t.Errorf("language %q missing after editing track 1; got %+v", want, after)
		}
	}
	// The edited track's siblings must still be marked foreign (this
	// server never touched them) and the edited one preserves whatever
	// handler its tool wrote, i.e. still not HandlerName either — only
	// AllowForeign was set, nothing here claims it as ours.
	for _, s := range after {
		if s.Handler == HandlerName {
			t.Errorf("track (lang %s) reads as ours; WriteTrack must preserve a foreign handler, not claim it", s.Language)
		}
	}

	// Video and audio must survive.
	tech, err := mediainfo.Probe(path)
	if err != nil {
		t.Fatal(err)
	}
	if tech.VideoCodec == "" || tech.AudioCodec == "" {
		t.Errorf("a stream was lost: video=%q audio=%q", tech.VideoCodec, tech.AudioCodec)
	}
}

// TestWriteTrackRefusesForeignWithoutOptIn: the default must reproduce
// Write's own refusal exactly, or relaxing the gate for the editor would
// silently relax it for everyone.
func TestWriteTrackRefusesForeignWithoutOptIn(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")
	addForeignSubs(t, path)

	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	err = WriteTrack(context.Background(), path, 0, twoCues(), EditOptions{})
	if !errors.Is(err, ErrForeignSubtitles) {
		t.Fatalf("err = %v, want ErrForeignSubtitles", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Error("the file was modified despite the refusal")
	}
}

// TestWriteTrackPreservesOwnHandlerAndSiblingUnaffected: editing our own
// track keeps it marked ours, and editing it does not require
// AllowForeign at all.
func TestWriteTrackPreservesOwnHandlerAndSiblingUnaffected(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")

	if err := Write(context.Background(), path, twoCues(), Options{Language: "en"}); err != nil {
		t.Fatalf("seeding our own track: %v", err)
	}

	edited := []Cue{{Start: 0, End: 3 * time.Second, Text: "Edited via the editor."}}
	if err := WriteTrack(context.Background(), path, 0, edited, EditOptions{}); err != nil {
		t.Fatalf("WriteTrack on our own track: %v", err)
	}

	subs := subsOf(t, path)
	if len(subs) != 1 {
		t.Fatalf("got %d subtitle tracks, want 1", len(subs))
	}
	if subs[0].Handler != HandlerName {
		t.Errorf("handler = %q, want %q — an edited ours-track must stay ours", subs[0].Handler, HandlerName)
	}
	if subs[0].Language != "eng" {
		t.Errorf("language = %q, want eng (unspecified language must be preserved)", subs[0].Language)
	}
}

// TestWriteTrackLanguageOverride: an explicit Language in EditOptions must
// take effect, converted the same way Write's own Options.Language is.
func TestWriteTrackLanguageOverride(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")
	if err := Write(context.Background(), path, twoCues(), Options{Language: "en"}); err != nil {
		t.Fatalf("seeding our own track: %v", err)
	}

	if err := WriteTrack(context.Background(), path, 0, twoCues(), EditOptions{Language: "fr"}); err != nil {
		t.Fatalf("WriteTrack: %v", err)
	}
	subs := subsOf(t, path)
	if len(subs) != 1 || subs[0].Language != "fra" {
		t.Fatalf("got %+v, want a single track with language fra", subs)
	}
}

// TestWriteTrackOutOfRange: a track ordinal the file does not have is a
// bad request, not a silent no-op.
func TestWriteTrackOutOfRange(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")
	if err := Write(context.Background(), path, twoCues(), Options{Language: "en"}); err != nil {
		t.Fatalf("seeding our own track: %v", err)
	}
	if err := WriteTrack(context.Background(), path, 5, twoCues(), EditOptions{}); !errors.Is(err, ErrTrackNotFound) {
		t.Fatalf("err = %v, want ErrTrackNotFound", err)
	}
}

// TestDeleteTrackRemovesOnlyThatOrdinal mirrors
// TestWriteTrackFourTrackRoundTrip: deleting one track among several must
// leave the rest — and video/audio — untouched.
func TestDeleteTrackRemovesOnlyThatOrdinal(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")
	addFourForeignTracks(t, path)

	before := subsOf(t, path)
	if len(before) != 4 {
		t.Fatalf("fixture has %d subtitle tracks, want 4", len(before))
	}

	if err := DeleteTrack(context.Background(), path, 1); err != nil {
		t.Fatalf("DeleteTrack: %v", err)
	}

	after := subsOf(t, path)
	if len(after) != 3 {
		t.Fatalf("got %d subtitle tracks after deleting one, want 3", len(after))
	}
	gotLangs := map[string]bool{}
	for _, s := range after {
		gotLangs[s.Language] = true
	}
	for _, want := range []string{"deu", "spa", "fra"} {
		if !gotLangs[want] {
			t.Errorf("language %q missing after deleting track 1; got %+v", want, after)
		}
	}
	if gotLangs["eng"] {
		t.Errorf("deleted track (eng) still present: %+v", after)
	}

	tech, err := mediainfo.Probe(path)
	if err != nil {
		t.Fatal(err)
	}
	if tech.VideoCodec == "" || tech.AudioCodec == "" {
		t.Errorf("a stream was lost: video=%q audio=%q", tech.VideoCodec, tech.AudioCodec)
	}
}

// TestDeleteTrackSucceedsOnForeignTrackWithNoOptIn pins the deliberate
// design decision that DeleteTrack, unlike WriteTrack, has no
// ErrForeignSubtitles gate — a future change cannot silently reintroduce
// one without breaking this test.
func TestDeleteTrackSucceedsOnForeignTrackWithNoOptIn(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")
	addForeignSubs(t, path)

	if err := DeleteTrack(context.Background(), path, 0); err != nil {
		t.Fatalf("DeleteTrack on a foreign track: %v", err)
	}
	if got := subsOf(t, path); len(got) != 0 {
		t.Fatalf("got %d subtitle tracks after deleting the only one, want 0", len(got))
	}
}

func TestDeleteTrackOutOfRange(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")
	if err := Write(context.Background(), path, twoCues(), Options{Language: "en"}); err != nil {
		t.Fatalf("seeding our own track: %v", err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteTrack(context.Background(), path, 5); !errors.Is(err, ErrTrackNotFound) {
		t.Fatalf("err = %v, want ErrTrackNotFound", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Error("the file was modified despite the refusal")
	}
}

func TestDeleteTrackRefusesUnsupportedContainer(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clip.mkv")
	if err := os.WriteFile(path, []byte("not really a matroska"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := DeleteTrack(context.Background(), path, 0)
	if !errors.Is(err, ErrUnsupportedContainer) {
		t.Fatalf("err = %v, want ErrUnsupportedContainer", err)
	}
}

// TestDeleteTrackLastOneLeavesFileWithNoSubtitles is the case the
// frontend's "no tracks remain → back to details" path depends on
// existing cleanly at the storage layer.
func TestDeleteTrackLastOneLeavesFileWithNoSubtitles(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")
	if err := Write(context.Background(), path, twoCues(), Options{Language: "en"}); err != nil {
		t.Fatalf("seeding our own track: %v", err)
	}

	if err := DeleteTrack(context.Background(), path, 0); err != nil {
		t.Fatalf("DeleteTrack: %v", err)
	}

	if got := subsOf(t, path); len(got) != 0 {
		t.Errorf("got %d subtitle tracks after deleting the only one, want 0", len(got))
	}
	tech, err := mediainfo.Probe(path)
	if err != nil {
		t.Fatal(err)
	}
	if tech.VideoCodec == "" || tech.AudioCodec == "" {
		t.Errorf("a stream was lost: video=%q audio=%q", tech.VideoCodec, tech.AudioCodec)
	}
}

// TestDeleteTrackPreservesRating mirrors TestWritePreservesRating — the
// same Fixup is reused here, and the same trap applies.
func TestDeleteTrackPreservesRating(t *testing.T) {
	requireFFmpeg(t)
	if !tagwrite.Available() {
		t.Skip("kid3-cli not installed")
	}
	dir := t.TempDir()
	path := sampleMP4(t, dir, "rated.mp4")
	addFourForeignTracks(t, path)

	five := 5
	if err := tagwrite.Write(path, tagwrite.Fields{Rating: &five}); err != nil {
		t.Fatalf("setting the rating: %v", err)
	}
	before := ratingOf(t, path)
	if before == 0 {
		t.Skip("could not establish a rating to preserve")
	}

	if err := DeleteTrack(context.Background(), path, 0); err != nil {
		t.Fatalf("DeleteTrack: %v", err)
	}
	if got := ratingOf(t, path); got != before {
		t.Errorf("rating = %d after deleting a subtitle track, want %d — the Fixup did not run", got, before)
	}
}

// ratingOf reads the star rating back through the same path the product
// uses, returning 0 when there is none.
func ratingOf(t *testing.T, path string) int {
	t.Helper()
	tags, err := mp4tags.ParseFile(path)
	if err != nil {
		t.Fatalf("reading mp4 tags: %v", err)
	}
	if tags.Rating == "" {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(tags.Rating))
	if err != nil {
		t.Fatalf("rating %q is not a number", tags.Rating)
	}
	return n
}

// TestParseSRTRoundTrip: ParseSRT reads back what RenderSRT writes, plus
// ffmpeg's own quirks — CRLF, no trailing blank line, a styled cue, and a
// position hint after the end time.
func TestParseSRTRoundTrip(t *testing.T) {
	cues := []Cue{
		{Start: 1500 * time.Millisecond, End: 3 * time.Second, Text: "first\nsecond line"},
		{Start: time.Hour + 2*time.Minute + 3*time.Second + 45*time.Millisecond, End: time.Hour + 2*time.Minute + 4*time.Second, Text: "<i>later</i>"},
	}
	got := ParseSRT(RenderSRT(cues))
	if len(got) != 2 || got[0] != cues[0] || got[1] != cues[1] {
		t.Errorf("round trip = %+v, want %+v", got, cues)
	}
	quirky := "1\r\n00:00:01,000 --> 00:00:02,000 X1:0 X2:0\r\nhi\r\n\r\nnot a cue\r\n\r\n2\r\n00:00:03.000 --> 00:00:04.000\r\nbye"
	got = ParseSRT(quirky)
	want := []Cue{{Start: time.Second, End: 2 * time.Second, Text: "hi"}, {Start: 3 * time.Second, End: 4 * time.Second, Text: "bye"}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("quirky = %+v, want %+v", got, want)
	}
}
