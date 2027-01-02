// Package whisper transcribes speech in a media file into timed cues by
// exec'ing whisper.cpp's whisper-cli.
//
// Exec'd, never linked, which keeps CGO_ENABLED=0 and the single static
// binary intact. This is the established convention rather than a new one:
// Available() is an exec.LookPath one-liner in nine other packages already
// (remux, chapterwrite, mediainfo, tagwrite, photometa, tagnormalize,
// photowrite, photoconvert, similar), and this is the tenth.
//
// # Two separate dependencies, arriving two different ways
//
// The binary is a build-time choice: apt-get on the Ubuntu 26.04 runtime
// image (universe ships whisper.cpp, and with it /usr/bin/whisper-cli), or
// a Homebrew build copied into Contents/Helpers in the macOS bundle, the
// same way ffmpeg and heif-convert already arrive. A container that
// installed its own tools at runtime would have stopped describing what it
// runs.
//
// The *model* is data, and arrives at runtime through internal/setup —
// Settings > Setup, off by default, pinned URL and digest. That asymmetry
// is deliberate and load-bearing: see ModelPath.
//
// # This package transcribes and nothing else
//
// It produces cues. It does not mux them into a file, does not touch the
// database, and does not fetch anything — in particular it imports
// internal/setup for Path only, and must never call setup.Install. A user
// pressing "transcribe" on a server with no model gets a refusal naming
// the Setup page, never a download.
package whisper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/nice"
	"github.com/tidecomb/tidecomb-server/internal/setup"
)

// Binary is the whisper.cpp CLI this package execs. Both shipping targets
// install it under this name — Ubuntu's whisper.cpp package and Homebrew's
// whisper-cpp formula agree, which is why no fallback name is tried.
const Binary = "whisper-cli"

// ModelComponent is the internal/setup component this package expects its
// model from. Named here rather than in internal/setup because it is this
// feature's knowledge, not the registry's: setup stays ignorant of what any
// component is for.
const ModelComponent = "whisper-base"

// VADModelComponent is the internal/setup component this package expects
// its voice-activity-detection model from — see VADModelPath, which
// resolves it the same way ModelPath resolves ModelComponent.
const VADModelComponent = "whisper-vad"

// AutoDetect asks whisper-cli to identify the spoken language itself.
//
// ⚠️ It is also this package's default, and deliberately differs from
// whisper-cli's own: that defaults to "en", so a multilingual model handed
// French audio with no -l flag transcribes it as though it were English and
// returns confident nonsense. Silence is a better failure than fluent
// garbage, and autodetect avoids both.
const AutoDetect = "auto"

// sampleRate is what whisper.cpp requires of its input: 16 kHz mono PCM.
// Not a preference — whisper-cli reads WAV through miniaudio and rejects
// anything else outright, which is why Transcribe always decodes first.
const sampleRate = "16000"

var (
	// ErrNoBinary: whisper-cli is not installed. On a container that means
	// the image was built without it; on macOS it means a bundle missing a
	// helper. Neither is something the server can fix at runtime.
	ErrNoBinary = errors.New("whisper: whisper-cli is not installed")

	// ErrNoModel: the binary is here but no model file is. This one *is*
	// fixable by the operator, from Settings > Setup, which is why it is
	// distinct from ErrNoBinary rather than one "unavailable".
	ErrNoModel = errors.New("whisper: no model file; install one from Settings > Setup")
)

// Available reports whether whisper-cli can be found on PATH.
//
// Deliberately *not* the whole readiness question — a binary with no model
// transcribes nothing. See Ready.
func Available() bool {
	_, err := exec.LookPath(Binary)
	return err == nil
}

// whisperEnv returns the environment to run whisper-cli (or whisper-bench)
// with. nil means "inherit the parent's, unmodified" — exec.Cmd's own
// default, and what every platform except a packaged macOS build wants.
//
// # Why macOS needs this and nothing else does
//
// ggml's compute backends (Metal, CPU, BLAS) are not linked into libggml —
// they are plugins, dlopen'd by name at startup. Homebrew's whisper-cpp/
// ggml formulas find them by scanning a directory path baked into
// libggml.dylib at *compile* time (Homebrew's own Cellar libexec/), which
// exists only on the machine that built it. Ubuntu's apt package has the
// same plugin architecture but installs to a fixed system path that a real
// `apt install` on the end user's own machine recreates — so Linux never
// has this problem. A relocatable macOS .app has no equivalent fixed path:
// measured 2026-09-03, a whisper-cli bundled via plain dylibbundler
// (packaging/macos/build-dmg.sh) finds *zero* compute backends on a
// machine without that exact Homebrew Cellar path and cannot run at all —
// not slow, entirely non-functional.
//
// # CPU is not optional, even when Metal does the compute
//
// The first fix attempted here bundled Metal alone, on the reasoning that
// Apple Silicon always has it. Measured 2026-09-03: that crashes on every
// machine, Metal included — whisper_init's make_buft_list hits
// `GGML_ASSERT(device) failed` in ggml-backend.cpp because it always wants
// a CPU backend registered too, for buffer-type bookkeeping, independent
// of what actually runs the compute. So both are required, not one.
//
// # The two mechanisms this leans on
//
// packaging/macos/bundle.py's patch_ggml step rewrites the compiled-in
// Cellar path inside the bundled libggml.dylib to the relative string ".".
// Pointed at a real (if relative) location again, ggml's own directory
// scan works as designed — including its chip-generation scoring, which
// picks the right one of the three bundled libggml-cpu-apple_*.so
// variants for whichever Apple Silicon generation is actually running,
// without this code having to know or guess which. Measured 2026-09-03:
// that "." resolves relative to whisper-cli's own location (like
// @executable_path, not the process's working directory — confirmed by
// running the bundled binary from an unrelated cwd with the real
// Homebrew path made inaccessible, which still found the bundled CPU
// backend), so nothing here needs to set the subprocess's directory.
//
// Measured 2026-09-03: that relative scan finds CPU, but never attempts
// Metal on its own — GPU discovery apparently does not go through the
// same scan the CPU fallback does. GGML_BACKEND_PATH closes that gap: an
// env var naming one extra backend to load, resolved through a real
// dlopen() call rather than the directory scan — which is why
// @executable_path (understood by dlopen itself, the same as it already
// is for whisper-cli's own linked libraries) works here and is used
// rather than a plain relative path, which dlopen would instead resolve
// against the process's cwd. Confirmed 2026-09-03: with both in place, a
// 30 s clip through the bundled whisper-cli takes 0.11 s of CPU time
// against 5.0 s with GGML_BACKEND_PATH unset — Metal is genuinely doing
// the compute, not just initializing cosmetically.
//
// No further fallback: if Metal fails to initialize for some reason, the
// bundled whisper-cli currently has no accelerated path to fall back to —
// bundling BLAS too is future work, not yet measured on macOS. Either way
// a failure here runs through the ordinary error path — no crash, no
// partial file, since internal/subwrite only commits after a run has
// actually produced cues.
//
// The empty-check respects a deployment that already sets its own
// GGML_BACKEND_PATH for some other reason — the same "the flag stays the
// override" posture ModelPath takes with $TIDECOMB_WHISPER_MODEL.
func whisperEnv() []string {
	if runtime.GOOS != "darwin" || os.Getenv("GGML_BACKEND_PATH") != "" {
		return nil
	}
	return append(os.Environ(), "GGML_BACKEND_PATH=@executable_path/libggml-metal.so")
}

// ModelPath resolves which model file to use, or "" when none does.
//
// Two sources, in order:
//
//  1. override — the --whisper-model flag or $TIDECOMB_WHISPER_MODEL. A
//     deployment that manages its own model, or wants a larger one than the
//     registry offers, keeps working and keeps precedence.
//  2. The file internal/setup installs, <data dir>/plugins/ggml-base.bin.
//
// The second is what closes the gap between two halves of the same product.
// Without it a user installs the model from Settings > Setup, sees it
// reported installed, and finds transcription still unavailable — each half
// believing it did its job. Existence is checked, not assumed: a path that
// names nothing is the same as no path at all, since the only use of this
// value is to hand it to whisper-cli.
func ModelPath(dataDir, override string) string {
	if override != "" {
		if isFile(override) {
			return override
		}
		// A configured override that does not resolve is not silently
		// replaced by the installed model: the operator asked for a
		// specific file, and quietly transcribing with a different one is
		// worse than reporting nothing.
		return ""
	}
	c, ok := setup.Find(ModelComponent)
	if !ok {
		return ""
	}
	if p := setup.Path(dataDir, c); p != "" && isFile(p) {
		return p
	}
	return ""
}

func isFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// VADModelPath resolves which VAD model file to use, or "" when none does.
//
// Mirrors ModelPath exactly — same two-source precedence (an override,
// then whatever internal/setup installed for VADModelComponent), same
// existence check rather than assumed presence. Unlike the base model,
// "" here is not a deployment error: VAD is used automatically whenever
// this resolves to something, and the pipeline behaves exactly as it does
// today (no --vad flag at all) when it doesn't. See buildArgs.
func VADModelPath(dataDir, override string) string {
	if override != "" {
		if isFile(override) {
			return override
		}
		// Same posture as ModelPath's bad-override case: a configured
		// override that does not resolve is not silently replaced by the
		// installed model.
		return ""
	}
	c, ok := setup.Find(VADModelComponent)
	if !ok {
		return ""
	}
	if p := setup.Path(dataDir, c); p != "" && isFile(p) {
		return p
	}
	return ""
}

// Ready reports whether this server can actually transcribe: the binary is
// installed *and* a model resolves. This is the check a capability should
// be advertised on — a server that says it transcribes and then fails on
// every attempt is worse than one that says it cannot.
func Ready(dataDir, override string) bool {
	return Available() && ModelPath(dataDir, override) != ""
}

// Cue is one transcript segment: a span of the timeline and what was said
// in it.
//
// Durations rather than float seconds, because whisper-cli reports integer
// milliseconds and every consumer of this (a WebVTT cue, a mov_text sample,
// a seekable search hit) wants an exact offset rather than a rounded one.
type Cue struct {
	Start time.Duration
	End   time.Duration
	Text  string
}

// Result is a finished transcription.
type Result struct {
	// Language is what whisper reported, which with AutoDetect is what it
	// decided rather than what it was told. Worth surfacing: a wrong
	// detection is the most likely cause of a transcript that reads as
	// nonsense.
	Language string
	Cues     []Cue
}

// Text joins every cue into one blob, for a search index that wants prose
// rather than timings. Cue order is whisper's own, which is chronological.
func (r Result) Text() string {
	parts := make([]string, 0, len(r.Cues))
	for _, c := range r.Cues {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, " ")
}

// Options configures one transcription.
type Options struct {
	// Model is the path to the ggml weights. Required; ModelPath resolves
	// it. Passed explicitly rather than resolved inside Transcribe so a
	// caller that already checked Ready does not pay for the stat twice and
	// cannot race between the check and the run.
	Model string

	// Language is a BCP-47-ish hint ("en", "fr") or AutoDetect. Empty means
	// AutoDetect — see that constant for why this package overrides
	// whisper-cli's own "en" default.
	Language string

	// Threads caps CPU use; 0 leaves whisper-cli's own default.
	Threads int

	// OnProgress, when set, is called with a percentage as whisper-cli
	// reports it. Coarse by nature: whisper works in 30-second chunks and
	// fires one callback per chunk, so a two-minute file yields roughly
	// four updates and a clip shorter than 30 seconds yields only 100%.
	// That is still the difference between a progress bar and a spinner on
	// the long files where it matters.
	OnProgress func(percent int)

	// Translate asks for English output regardless of the spoken language.
	//
	// ⚠️ Whisper translates *into English only*. This is not a general
	// translation switch and must never be presented as one — a larger
	// model improves accuracy and source coverage, not the choice of
	// target language.
	Translate bool

	// SuppressNonSpeech asks whisper-cli to suppress non-speech tokens via
	// -sns/--suppress-nst — the bracketed annotations it sometimes emits for
	// music, laughter, applause, etc. instead of staying silent.
	SuppressNonSpeech bool

	// VADModel is the path to a Silero VAD model. Empty means no --vad
	// flag at all — the pipeline behaves exactly as it does without this
	// field. Set, it trims non-speech audio before whisper-cli ever
	// decodes it, which fixes not just hallucinated text (SuppressNonSpeech's
	// job) but the cue *span* itself: without VAD, a cue can cover a
	// silence or music gap after the last real word and read as the
	// caption lingering on screen. VADModelPath resolves this the same way
	// ModelPath resolves Model; every tuning flag beyond -vm is left at
	// whisper-cli's own defaults.
	VADModel string

	// NiceLevel overrides the package-wide niceness (internal/nice.Level)
	// for this run's ffmpeg decode and whisper-cli exec, both of which
	// otherwise run at the same priority as everything else this process
	// nices. Zero means "use the configured default" — every caller
	// except a batch queue over a selection, which passes
	// nice.BatchLevel() so a long unattended pass yields to an
	// interactive one-off transcription rather than competing with it
	// evenly for the CPU.
	NiceLevel int
}

// whisperJSON is the shape whisper-cli -oj writes. Only the fields this
// package uses are declared; the file also carries model geometry and
// system info that nothing here needs.
type whisperJSON struct {
	Result struct {
		Language string `json:"language"`
	} `json:"result"`
	Transcription []struct {
		Offsets struct {
			// Milliseconds, integers. The sibling "timestamps" object
			// carries the same values as "00:00:02,840" strings; the
			// integers are used because they need no parsing and no
			// locale-dependent separator.
			From int64 `json:"from"`
			To   int64 `json:"to"`
		} `json:"offsets"`
		Text string `json:"text"`
	} `json:"transcription"`
}

// Transcribe produces cues for the speech in mediaPath.
//
// Two processes, in order: ffmpeg decodes the audio to the 16 kHz mono WAV
// whisper.cpp requires (it reads WAV through miniaudio and rejects
// everything else, so this is a hard requirement rather than a
// normalisation), then whisper-cli transcribes that.
//
// Both run under internal/nice. A transcription is minutes of saturated CPU
// on the machine someone is also using to browse their library, and the
// same argument that niced the conversion pass applies here with more
// force.
//
// mediaPath is only read. Nothing is written except into a temporary
// directory that is removed before returning — muxing the result into the
// file is a separate concern and a separate package.
func Transcribe(ctx context.Context, mediaPath string, opt Options) (Result, error) {
	if !Available() {
		return Result{}, ErrNoBinary
	}
	if opt.Model == "" {
		return Result{}, ErrNoModel
	}

	dir, err := os.MkdirTemp("", "tc-whisper-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(dir)

	wav := filepath.Join(dir, "audio.wav")
	if err := decode(ctx, mediaPath, wav, opt.NiceLevel); err != nil {
		return Result{}, err
	}

	// -of takes a path without an extension; whisper-cli appends .json.
	prefix := filepath.Join(dir, "out")
	if err := run(ctx, wav, prefix, opt); err != nil {
		return Result{}, err
	}

	raw, err := os.ReadFile(prefix + ".json")
	if err != nil {
		return Result{}, fmt.Errorf("whisper: reading transcript: %w", err)
	}
	return parse(raw)
}

// decode extracts the first decodable audio stream as 16 kHz mono PCM.
//
// -map 0:a:N is explicit rather than relying on -vn: a file with no audio
// then fails with ffmpeg saying so, instead of producing an empty WAV that
// whisper would dutifully transcribe as silence — and Whisper on silence
// does not return nothing, it hallucinates ("Thank you.", subtitle-site
// credits). An empty transcript and a hallucinated one look identical
// downstream, so the failure belongs here where it is still legible.
func decode(ctx context.Context, src, dst string, niceLevel int) error {
	cmd := nice.CommandContextAt(ctx, effectiveNice(niceLevel), "ffmpeg",
		"-v", "error", "-y",
		"-i", src,
		"-map", fmt.Sprintf("0:a:%d", mediainfo.AudioStream(ctx, src, effectiveNice(niceLevel))),
		"-vn",
		"-ac", "1",
		"-ar", sampleRate,
		"-c:a", "pcm_s16le",
		"-f", "wav",
		dst,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("whisper: decoding audio from %s: %v: %s",
			filepath.Base(src), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// effectiveNice resolves a caller-supplied override against the package
// default, so decode and run share one rule for "0 means unset" rather
// than each re-deciding it.
func effectiveNice(niceLevel int) int {
	if niceLevel > 0 {
		return niceLevel
	}
	return nice.Level()
}

// buildArgs assembles whisper-cli's argument list for a run over an
// already-decoded WAV. Split out from run() so the flag set can be asserted
// on directly, without depending on the real binary being installed.
func buildArgs(wav, prefix string, opt Options) []string {
	lang := opt.Language
	if lang == "" {
		lang = AutoDetect
	}
	args := []string{
		"-m", opt.Model,
		"-f", wav,
		"-l", lang,
		"-oj",         // machine-readable output, written to prefix+".json"
		"-of", prefix, //
		"-np", // suppress the timing chatter; errors survive it
	}
	if opt.SuppressNonSpeech {
		args = append(args, "-sns")
	}
	if opt.VADModel != "" {
		args = append(args, "--vad", "-vm", opt.VADModel)
	}
	if opt.OnProgress != nil {
		// -pp survives -np: verified, because "no prints" reads as though
		// it would suppress this and does not.
		args = append(args, "-pp")
	}
	if opt.Threads > 0 {
		args = append(args, "-t", fmt.Sprint(opt.Threads))
	}
	if opt.Translate {
		args = append(args, "-tr")
	}
	return args
}

// run invokes whisper-cli over an already-decoded WAV.
func run(ctx context.Context, wav, prefix string, opt Options) error {
	args := buildArgs(wav, prefix, opt)

	cmd := nice.CommandContextAt(ctx, effectiveNice(opt.NiceLevel), Binary, args...)
	cmd.Env = whisperEnv()
	// Stderr is scanned rather than buffered whole: progress arrives there
	// while the process runs, so waiting for it to exit would deliver every
	// update at once, after they stopped being useful.
	sink := &stderrSink{onProgress: opt.OnProgress}
	cmd.Stderr = sink
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("whisper: %v: %s", err, sink.tail())
	}
	return nil
}

// progressRe matches whisper-cli's -pp line, e.g.
// "whisper_print_progress_callback: progress =  27%".
var progressRe = regexp.MustCompile(`progress\s*=\s*(\d+)\s*%`)

// maxTailLines is how much of stderr is kept for an error message. Bounded
// because ggml prints a backend banner and a timings block around every
// run, and an error is far more legible ending at the last few lines than
// beginning with shader-compilation notices.
const maxTailLines = 8

// stderrSink scans whisper-cli's stderr for progress while keeping the tail
// for an error message.
type stderrSink struct {
	onProgress func(int)
	partial    []byte
	lines      []string
	last       int
}

func (w *stderrSink) Write(p []byte) (int, error) {
	w.partial = append(w.partial, p...)
	for {
		i := bytes.IndexByte(w.partial, '\n')
		if i < 0 {
			break
		}
		w.line(string(w.partial[:i]))
		w.partial = w.partial[i+1:]
	}
	return len(p), nil
}

func (w *stderrSink) line(s string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return
	}
	if m := progressRe.FindStringSubmatch(s); m != nil {
		// Repeats are dropped: whisper re-reports the same percentage on
		// every segment within a chunk, and a caller taking a lock per
		// call should not pay for that.
		if n, err := strconv.Atoi(m[1]); err == nil && n != w.last {
			w.last = n
			if w.onProgress != nil {
				w.onProgress(n)
			}
		}
		return // progress lines are noise in an error message
	}
	w.lines = append(w.lines, s)
	if len(w.lines) > maxTailLines {
		w.lines = w.lines[len(w.lines)-maxTailLines:]
	}
}

func (w *stderrSink) tail() string {
	if len(w.partial) > 0 {
		w.line(string(w.partial))
		w.partial = nil
	}
	return strings.Join(w.lines, "; ")
}

// parse converts whisper-cli's JSON into cues.
//
// Cue text is trimmed: whisper emits every segment with a leading space
// ("​ The quick brown fox"), which is an artefact of how it detokenises and
// not part of what was said. A segment that trims to nothing is dropped
// rather than kept as an empty cue.
func parse(raw []byte) (Result, error) {
	var doc whisperJSON
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Result{}, fmt.Errorf("whisper: parsing transcript: %w", err)
	}
	res := Result{
		Language: doc.Result.Language,
		Cues:     make([]Cue, 0, len(doc.Transcription)),
	}
	for _, seg := range doc.Transcription {
		text := strings.TrimSpace(seg.Text)
		if text == "" {
			continue
		}
		res.Cues = append(res.Cues, Cue{
			Start: time.Duration(seg.Offsets.From) * time.Millisecond,
			End:   time.Duration(seg.Offsets.To) * time.Millisecond,
			Text:  text,
		})
	}
	return res, nil
}
