package whisper

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// requireTools skips unless the whole pipeline is present. Both are needed:
// ffmpeg decodes and whisper-cli transcribes, and a skip naming which one
// is missing beats a failure that does not.
func requireTools(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("whisper-cli not installed")
	}
}

// modelForTest finds a real model to run against. There is no fixture for
// this — the smallest real weights are tens of megabytes, far too large to
// commit — so the test runs only where one has been installed, and skips
// everywhere else rather than pretending to cover the exec path.
//
// $TIDECOMB_TEST_WHISPER_MODEL points at one; otherwise the model this server
// would itself use is tried, so a developer who installed it from
// Settings > Setup gets the coverage for free.
func modelForTest(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("TIDECOMB_TEST_WHISPER_MODEL"); p != "" && isFile(p) {
		return p
	}
	if p := ModelPath(os.Getenv("TIDECOMB_DATA_DIR"), ""); p != "" {
		return p
	}
	t.Skip("no whisper model; set TIDECOMB_TEST_WHISPER_MODEL to run this")
	return ""
}

// vadModelForTest is modelForTest's counterpart for the VAD model. Same
// reasoning: no fixture, run only where one is installed, skip elsewhere
// rather than pretending to cover the --vad exec path.
//
// $TIDECOMB_TEST_WHISPER_VAD_MODEL points at one; otherwise the model this
// server would itself use is tried.
func vadModelForTest(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("TIDECOMB_TEST_WHISPER_VAD_MODEL"); p != "" && isFile(p) {
		return p
	}
	if p := VADModelPath(os.Getenv("TIDECOMB_DATA_DIR"), ""); p != "" {
		return p
	}
	t.Skip("no VAD model; set TIDECOMB_TEST_WHISPER_VAD_MODEL to run this")
	return ""
}

// silentMP4 builds a short MP4 carrying an audio track and nothing said.
func silentMP4(t *testing.T, dir string, seconds int) string {
	t.Helper()
	path := filepath.Join(dir, "silent.mp4")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono",
		"-t", strconv.Itoa(seconds), "-c:a", "aac", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building fixture: %v: %s", err, out)
	}
	return path
}

// TestTranscribeRunsEndToEnd exercises the two processes and the parse: an
// MP4 goes in, a Result comes out. The transcript's *content* is not
// asserted — on silence Whisper hallucinates rather than returning nothing,
// which is a documented property of the model and not something this
// package can or should correct. What is asserted is that the pipeline
// completes, reports a language, and returns well-formed cues.
func TestTranscribeRunsEndToEnd(t *testing.T) {
	requireTools(t)
	model := modelForTest(t)

	dir := t.TempDir()
	media := silentMP4(t, dir, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := Transcribe(ctx, media, Options{Model: model, Language: "en"})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if res.Language == "" {
		t.Error("no language reported")
	}
	for i, c := range res.Cues {
		if c.End < c.Start {
			t.Errorf("cue %d ends before it starts: %v..%v", i, c.Start, c.End)
		}
		if c.Text == "" {
			t.Errorf("cue %d has empty text, which parse should have dropped", i)
		}
	}
	// Nothing may be left behind: the temp dir is the package's own and is
	// removed, and the source file is only ever read.
	if _, err := os.Stat(media); err != nil {
		t.Errorf("source file disturbed: %v", err)
	}
}

// TestTranscribeRunsEndToEndWithVAD is TestTranscribeRunsEndToEnd's
// counterpart with --vad -vm actually on the whisper-cli command line
// against the real binary — proof the flag is accepted and the pipeline
// still completes, not a claim about caption timing (that needs real
// speech and non-speech audio, which stage 3 of the tracker item covers on
// a real file). Skips unless a VAD model is installed.
func TestTranscribeRunsEndToEndWithVAD(t *testing.T) {
	requireTools(t)
	model := modelForTest(t)
	vadModel := vadModelForTest(t)

	dir := t.TempDir()
	media := silentMP4(t, dir, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := Transcribe(ctx, media, Options{Model: model, VADModel: vadModel, Language: "en"})
	if err != nil {
		t.Fatalf("Transcribe with VAD: %v", err)
	}
	if res.Language == "" {
		t.Error("no language reported")
	}
	for i, c := range res.Cues {
		if c.End < c.Start {
			t.Errorf("cue %d ends before it starts: %v..%v", i, c.Start, c.End)
		}
	}
}

// TestTranscribeNoAudioStream: a video with no audio must fail with ffmpeg
// saying so, not silently produce an empty WAV that Whisper then
// hallucinates over. An empty transcript and an invented one are
// indistinguishable downstream, so this failure has to happen here.
func TestTranscribeNoAudioStream(t *testing.T) {
	requireTools(t)
	model := modelForTest(t)

	dir := t.TempDir()
	silent := filepath.Join(dir, "video-only.mp4")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=black:s=64x64:r=5", "-t", "1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", silent)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("could not build a video-only fixture: %v: %s", err, out)
	}

	_, err := Transcribe(context.Background(), silent, Options{Model: model})
	if err == nil {
		t.Fatal("a file with no audio transcribed without error")
	}
	if !strings.Contains(err.Error(), "decoding audio") {
		t.Errorf("error does not name the decode step: %v", err)
	}
}

// TestTranscribeCancelled: the Cancel button and shutdown both arrive as a
// cancelled context, and neither may hang or report success.
func TestTranscribeCancelled(t *testing.T) {
	requireTools(t)
	model := modelForTest(t)

	dir := t.TempDir()
	media := silentMP4(t, dir, 2)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Transcribe(ctx, media, Options{Model: model}); err == nil {
		t.Fatal("a cancelled transcription reported success")
	}
}
