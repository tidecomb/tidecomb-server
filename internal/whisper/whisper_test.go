package whisper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/setup"
)

// registerModel swaps in a throwaway registry carrying a whisper-base
// entry. The real registry has one, but a test that depends on the real
// one breaks the day someone renames the component — and the point here is
// the resolution logic, not the registry's contents.
func registerModel(t *testing.T) setup.Component {
	t.Helper()
	c := setup.Component{
		Name: ModelComponent, Kind: setup.KindLocalAsset,
		Enables: "transcription", AssetFile: "ggml-base.bin", SizeBytes: 4,
	}
	prev := setup.Components
	setup.Components = []setup.Component{c}
	t.Cleanup(func() { setup.Components = prev })
	return c
}

func placeModel(t *testing.T, dataDir, name string) string {
	t.Helper()
	dir := filepath.Join(dataDir, setup.Dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("ggml"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestModelPathUsesInstalledModel is the reconciliation this package exists
// to make good on: a model installed from Settings > Setup must be found
// without the operator also setting a flag. Without this, the Setup page
// reports success and transcription stays unavailable.
func TestModelPathUsesInstalledModel(t *testing.T) {
	c := registerModel(t)
	dataDir := t.TempDir()
	want := placeModel(t, dataDir, c.AssetFile)

	if got := ModelPath(dataDir, ""); got != want {
		t.Errorf("ModelPath = %q, want the installed model at %q", got, want)
	}
}

func TestModelPathEmptyWhenNothingInstalled(t *testing.T) {
	registerModel(t)
	if got := ModelPath(t.TempDir(), ""); got != "" {
		t.Errorf("ModelPath = %q with nothing installed, want empty", got)
	}
}

// TestModelPathOverrideWins: a deployment managing its own model keeps
// precedence over anything the Setup page installed.
func TestModelPathOverrideWins(t *testing.T) {
	c := registerModel(t)
	dataDir := t.TempDir()
	placeModel(t, dataDir, c.AssetFile)

	override := filepath.Join(t.TempDir(), "ggml-large.bin")
	if err := os.WriteFile(override, []byte("ggml"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ModelPath(dataDir, override); got != override {
		t.Errorf("ModelPath = %q, want the override %q", got, override)
	}
}

// TestModelPathBadOverrideDoesNotFallBack: an operator who named a specific
// file and got the path wrong must hear about it, not silently get a
// different model. Transcribing hours of audio with weights nobody chose is
// worse than transcribing nothing.
func TestModelPathBadOverrideDoesNotFallBack(t *testing.T) {
	c := registerModel(t)
	dataDir := t.TempDir()
	placeModel(t, dataDir, c.AssetFile)

	if got := ModelPath(dataDir, "/nonexistent/ggml-large.bin"); got != "" {
		t.Errorf("ModelPath = %q, want empty rather than a silent fallback", got)
	}
}

// TestModelPathIgnoresDirectory: a directory at the model path is a
// different problem than a missing file and must not read as a model.
func TestModelPathIgnoresDirectory(t *testing.T) {
	c := registerModel(t)
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, setup.Dir, c.AssetFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ModelPath(dataDir, ""); got != "" {
		t.Errorf("ModelPath = %q for a directory, want empty", got)
	}
}

// TestModelPathUnregisteredComponent covers a build whose registry does not
// carry the model entry at all — nothing should resolve, and nothing should
// panic.
func TestModelPathUnregisteredComponent(t *testing.T) {
	prev := setup.Components
	setup.Components = nil
	t.Cleanup(func() { setup.Components = prev })

	if got := ModelPath(t.TempDir(), ""); got != "" {
		t.Errorf("ModelPath = %q with no component registered, want empty", got)
	}
}

// registerVADModel is registerModel's counterpart for VADModelComponent —
// same reasoning: the resolution logic is what's under test, not the real
// registry's contents.
func registerVADModel(t *testing.T) setup.Component {
	t.Helper()
	c := setup.Component{
		Name: VADModelComponent, Kind: setup.KindLocalAsset,
		Enables: "fixes lingering captions", AssetFile: "ggml-silero-v6.2.0.bin", SizeBytes: 4,
	}
	prev := setup.Components
	setup.Components = []setup.Component{c}
	t.Cleanup(func() { setup.Components = prev })
	return c
}

// TestVADModelPathUsesInstalledModel mirrors TestModelPathUsesInstalledModel
// — VADModelPath is the same reconciliation for the VAD model.
func TestVADModelPathUsesInstalledModel(t *testing.T) {
	c := registerVADModel(t)
	dataDir := t.TempDir()
	want := placeModel(t, dataDir, c.AssetFile)

	if got := VADModelPath(dataDir, ""); got != want {
		t.Errorf("VADModelPath = %q, want the installed model at %q", got, want)
	}
}

// TestVADModelPathEmptyWhenNothingInstalled is the case that matters most
// for VAD specifically: unlike ModelPath, "" here is not a deployment
// error — it just means buildArgs omits --vad and the pipeline behaves
// exactly as it does today.
func TestVADModelPathEmptyWhenNothingInstalled(t *testing.T) {
	registerVADModel(t)
	if got := VADModelPath(t.TempDir(), ""); got != "" {
		t.Errorf("VADModelPath = %q with nothing installed, want empty", got)
	}
}

func TestVADModelPathOverrideWins(t *testing.T) {
	c := registerVADModel(t)
	dataDir := t.TempDir()
	placeModel(t, dataDir, c.AssetFile)

	override := filepath.Join(t.TempDir(), "ggml-silero-other.bin")
	if err := os.WriteFile(override, []byte("ggml"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := VADModelPath(dataDir, override); got != override {
		t.Errorf("VADModelPath = %q, want the override %q", got, override)
	}
}

func TestVADModelPathBadOverrideDoesNotFallBack(t *testing.T) {
	c := registerVADModel(t)
	dataDir := t.TempDir()
	placeModel(t, dataDir, c.AssetFile)

	if got := VADModelPath(dataDir, "/nonexistent/ggml-silero.bin"); got != "" {
		t.Errorf("VADModelPath = %q, want empty rather than a silent fallback", got)
	}
}

func TestTranscribeWithoutModelIsDistinctError(t *testing.T) {
	if !Available() {
		t.Skip("whisper-cli not installed")
	}
	_, err := Transcribe(context.Background(), "irrelevant.mp4", Options{})
	if !errors.Is(err, ErrNoModel) {
		t.Fatalf("err = %v, want ErrNoModel", err)
	}
}

// TestBuildArgsIncludesSuppressNonSpeech exercises the args-building seam
// directly so the -sns flag can be asserted on without whisper-cli
// installed.
func TestBuildArgsIncludesSuppressNonSpeech(t *testing.T) {
	args := buildArgs("in.wav", "out", Options{Model: "m.bin", SuppressNonSpeech: true})
	if !slices.Contains(args, "-sns") {
		t.Errorf("args = %v, want -sns present", args)
	}
}

func TestBuildArgsOmitsSuppressNonSpeechByDefault(t *testing.T) {
	args := buildArgs("in.wav", "out", Options{Model: "m.bin"})
	if slices.Contains(args, "-sns") {
		t.Errorf("args = %v, want -sns absent", args)
	}
}

// TestBuildArgsIncludesVAD exercises the same seam -sns was tested through:
// assert --vad -vm <path> lands in the args when VADModel is set, no real
// binary needed.
func TestBuildArgsIncludesVAD(t *testing.T) {
	args := buildArgs("in.wav", "out", Options{Model: "m.bin", VADModel: "vad.bin"})
	want := []string{"--vad", "-vm", "vad.bin"}
	if !containsSubsequence(args, want) {
		t.Errorf("args = %v, want %v present in order", args, want)
	}
}

func TestBuildArgsOmitsVADByDefault(t *testing.T) {
	args := buildArgs("in.wav", "out", Options{Model: "m.bin"})
	if slices.Contains(args, "--vad") {
		t.Errorf("args = %v, want --vad absent", args)
	}
}

// containsSubsequence reports whether want appears in args as a contiguous
// run, in order — buildArgs always emits --vad, -vm and the path together,
// so this checks the flag and its value are paired rather than merely both
// present somewhere in the list.
func containsSubsequence(args, want []string) bool {
	for i := 0; i+len(want) <= len(args); i++ {
		if slices.Equal(args[i:i+len(want)], want) {
			return true
		}
	}
	return false
}

// TestParse covers the shape whisper-cli -oj actually writes, captured from
// a real run rather than written from the documentation.
func TestParse(t *testing.T) {
	raw := []byte(`{
      "systeminfo": "WHISPER : COREML = 0 | ...",
      "model": {"type": "base", "multilingual": true},
      "params": {"model": "ggml-base.bin", "language": "en", "translate": false},
      "result": {"language": "en"},
      "transcription": [
        {"timestamps": {"from": "00:00:00,000", "to": "00:00:02,840"},
         "offsets": {"from": 0, "to": 2840},
         "text": " The quick brown fox jumps over the lazy dog."},
        {"timestamps": {"from": "00:00:02,840", "to": "00:00:05,360"},
         "offsets": {"from": 2840, "to": 5360},
         "text": " Media manager transcribes audio locally,"},
        {"offsets": {"from": 5360, "to": 5400}, "text": "   "}
      ]
    }`)

	got, err := parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.Language != "en" {
		t.Errorf("Language = %q, want en", got.Language)
	}
	// The whitespace-only third segment is dropped, not kept as an empty cue.
	if len(got.Cues) != 2 {
		t.Fatalf("got %d cues, want 2: %+v", len(got.Cues), got.Cues)
	}
	if got.Cues[0].Start != 0 || got.Cues[0].End != 2840*time.Millisecond {
		t.Errorf("cue 0 span = %v..%v", got.Cues[0].Start, got.Cues[0].End)
	}
	// Whisper prefixes every segment with a space; that is detokenisation,
	// not something anyone said.
	if got.Cues[0].Text != "The quick brown fox jumps over the lazy dog." {
		t.Errorf("cue 0 text = %q (leading space not trimmed?)", got.Cues[0].Text)
	}
	if got.Cues[1].Start != 2840*time.Millisecond {
		t.Errorf("cue 1 start = %v, want 2.84s", got.Cues[1].Start)
	}
	want := "The quick brown fox jumps over the lazy dog. Media manager transcribes audio locally,"
	if got.Text() != want {
		t.Errorf("Text() = %q", got.Text())
	}
}

func TestParseRejectsGarbage(t *testing.T) {
	if _, err := parse([]byte("not json")); err == nil {
		t.Fatal("garbage parsed without error")
	}
}

// TestParseEmptyTranscription: a file with no speech yields no cues and no
// error. Callers must be able to tell "nothing was said" from "it broke".
func TestParseEmptyTranscription(t *testing.T) {
	got, err := parse([]byte(`{"result":{"language":"en"},"transcription":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Cues) != 0 {
		t.Errorf("got %d cues from an empty transcription", len(got.Cues))
	}
	if got.Text() != "" {
		t.Errorf("Text() = %q, want empty", got.Text())
	}
}

// TestStderrSinkParsesProgress covers the scanner without needing the
// binary: the format is pinned from real -pp output.
func TestStderrSinkParsesProgress(t *testing.T) {
	var got []int
	w := &stderrSink{onProgress: func(n int) { got = append(got, n) }}

	// Written in pieces that split mid-line, because that is how a pipe
	// actually delivers them.
	for _, chunk := range []string{
		"load_backend: loaded BLAS backend\n",
		"whisper_print_progress_callback: progress =  27%\n",
		"whisper_print_progress_call",
		"back: progress =  53%\nwhisper_print_progress_callback: progress =  53%\n",
		"whisper_print_progress_callback: progress = 100%\n",
	} {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	want := []int{27, 53, 100}
	if len(got) != len(want) {
		t.Fatalf("progress = %v, want %v (a repeat should be dropped)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("progress = %v, want %v", got, want)
		}
	}
	// Progress lines must not pollute the error tail.
	if strings.Contains(w.tail(), "progress") {
		t.Errorf("tail carries progress noise: %q", w.tail())
	}
	if !strings.Contains(w.tail(), "BLAS") {
		t.Errorf("tail lost the real stderr: %q", w.tail())
	}
}

// TestStderrSinkBoundsTail: ggml prints a banner and a timings block around
// every run, so an unbounded tail would bury the actual error.
func TestStderrSinkBoundsTail(t *testing.T) {
	w := &stderrSink{}
	for i := 0; i < 50; i++ {
		w.Write([]byte(fmt.Sprintf("line %d\n", i)))
	}
	w.Write([]byte("error: the thing that actually went wrong\n"))
	tail := w.tail()
	if strings.Contains(tail, "line 0") {
		t.Errorf("tail is unbounded: %q", tail)
	}
	if !strings.Contains(tail, "actually went wrong") {
		t.Errorf("tail dropped the last line, which is the useful one: %q", tail)
	}
	if n := strings.Count(tail, ";") + 1; n > maxTailLines {
		t.Errorf("tail kept %d lines, want at most %d", n, maxTailLines)
	}
}

// TestTranscribeReportsProgress runs the real thing. The clip is short, so
// only the final callback is guaranteed — what is asserted is that the
// mechanism fires at all and reports a sane value.
func TestTranscribeReportsProgress(t *testing.T) {
	requireTools(t)
	model := modelForTest(t)
	dir := t.TempDir()
	media := silentMP4(t, dir, 2)

	var seen []int
	_, err := Transcribe(context.Background(), media, Options{
		Model:      model,
		Language:   "en",
		OnProgress: func(n int) { seen = append(seen, n) },
	})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if len(seen) == 0 {
		t.Fatal("no progress was reported; -pp may not have survived -np")
	}
	for _, n := range seen {
		if n < 0 || n > 100 {
			t.Errorf("progress %d out of range (all: %v)", n, seen)
		}
	}
	if seen[len(seen)-1] != 100 {
		t.Errorf("last progress = %d, want 100 (all: %v)", seen[len(seen)-1], seen)
	}
}
