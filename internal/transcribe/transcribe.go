// Package transcribe is the one operation the speech-to-text feature is
// made of: read a file, produce a transcript, write it into that same
// file, and re-state the record — as a single step.
//
// It exists because those parts must not be separable in practice.
// internal/whisper transcribes and knows nothing about files-as-records;
// internal/subwrite rewrites the file and never touches the database; and
// a rewrite that is not followed by a re-index leaves a record whose size,
// mtime and csig all describe bytes that no longer exist. The tracker item
// states that as an invariant — "a transcribe must re-index in the same
// operation" — and this package is where that becomes true rather than
// remaining advice.
//
// It deliberately has no HTTP, no job tracking and no progress reporting.
// A caller that wants those wraps this; see the dashboard action, which is
// still to be built.
package transcribe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
	"github.com/tidecomb/tidecomb-server/internal/whisper"
)

var (
	// ErrNotReady: whisper-cli or a model is missing. Distinguished from a
	// failure because it is a deployment state, not a fault, and the two
	// have different remedies — see whisper.ErrNoBinary / ErrNoModel, which
	// this wraps rather than flattens.
	ErrNotReady = errors.New("transcribe: this server cannot transcribe")

	// ErrLibraryOffline: the library path is not there. Every byte-touching
	// operation in the product refuses in this state rather than creating
	// files into an empty mount point.
	ErrLibraryOffline = errors.New("transcribe: library is offline")

	// ErrWrittenNotIndexed is the one error that does not mean "nothing
	// happened". The transcript IS in the file; only the record update
	// failed, so the file now looks new to the scanner. Callers must report
	// it distinctly — a generic failure message here would send someone
	// looking for a transcript that is already there.
	ErrWrittenNotIndexed = errors.New("transcribe: transcript written but the index update failed")
)

// Options configures one run.
type Options struct {
	// DataDir is the server's data directory, used to find a model
	// installed through Settings > Setup. ModelOverride is the
	// --whisper-model flag, which wins when set. See whisper.ModelPath.
	DataDir       string
	ModelOverride string

	// Language is a hint ("en"), or empty for autodetect. Whisper's own
	// default is English, which internal/whisper deliberately overrides.
	Language string

	// Threads caps CPU use; 0 leaves whisper-cli's default.
	Threads int

	// OnProgress, when set, receives whisper's percentage as it works.
	// Coarse — one callback per 30-second chunk — and it covers only the
	// transcription, which is where essentially all the time goes: the mux
	// that follows is a stream copy. A caller showing a bar should expect
	// it to reach 100% and then pause briefly while the file is rewritten.
	OnProgress func(percent int)

	// NiceLevel overrides internal/nice's configured default for this
	// run's ffmpeg and whisper-cli execs. Zero means "use the configured
	// default" — see whisper.Options.NiceLevel, which this passes through
	// unchanged.
	NiceLevel int
}

// Result reports what a run produced.
type Result struct {
	// Cues is how many segments were written. Zero is possible and is not
	// an error at this level — a file with no speech in it transcribes to
	// nothing — but Written will be false, because muxing an empty track
	// would rewrite the file to add nothing.
	Cues int
	// Language is what whisper reported, which under autodetect is what it
	// decided rather than what it was told.
	Language string
	// Written is whether the file was actually rewritten.
	Written bool
}

// Ready reports whether this server can transcribe at all: the binary and
// a model both resolve. Cheap enough to call before offering the action.
func Ready(opt Options) bool {
	return whisper.Ready(opt.DataDir, opt.ModelOverride)
}

// Supported reports whether a file's container can hold a transcript.
// A separate question from Ready, and worth asking separately: one is
// about the server, the other about the file.
func Supported(rel string) bool { return subwrite.Supported(rel) }

// Run transcribes the file with the given record id and writes the result
// into it, then re-states the record.
//
// The order is forced and is the whole point of this package:
//
//  1. transcribe — reads only
//  2. mux — the first and only step that writes, atomically
//  3. re-index — because step 2 changed size, mtime and csig
//
// A failure in step 1 or 2 leaves the file exactly as it was; internal/
// subwrite commits through a temp file and an atomic rename. A failure in
// step 3 returns ErrWrittenNotIndexed, which callers must not report as a
// plain failure.
//
// ⚠️ The caller still owns two gates this package cannot apply:
// library writability (the server's pathWritable is platform-specific and
// lives there) and the scan interlock — a scan walking this library while
// its bytes are rewritten is the hazard scanner.running exists to prevent.
func Run(ctx context.Context, s *db.Store, lib config.Library, fileID string, opt Options) (Result, error) {
	if !whisper.Available() {
		return Result{}, fmt.Errorf("%w: %w", ErrNotReady, whisper.ErrNoBinary)
	}
	model := whisper.ModelPath(opt.DataDir, opt.ModelOverride)
	if model == "" {
		return Result{}, fmt.Errorf("%w: %w", ErrNotReady, whisper.ErrNoModel)
	}
	// Never a hard requirement, unlike the base model above: "" here just
	// means whisper.Options.VADModel stays empty and buildArgs omits --vad
	// entirely, so the pipeline behaves exactly as it does without a VAD
	// model installed.
	vadModel := whisper.VADModelPath(opt.DataDir, "")
	// An absent library path means an unmounted volume, not an empty
	// library. Writing into it would create files in the mount point that
	// vanish behind the real data when it returns. ConvertContainers takes
	// the same precaution for the same reason.
	if info, err := os.Stat(lib.Path); err != nil || !info.IsDir() {
		return Result{}, fmt.Errorf("%w: %s", ErrLibraryOffline, lib.Path)
	}

	rel, _, _, err := s.FileIdentity(ctx, fileID)
	if err != nil {
		return Result{}, fmt.Errorf("transcribe: loading file %s: %w", fileID, err)
	}
	if !subwrite.Supported(rel) {
		return Result{}, fmt.Errorf("%w: %s — convert it to .mp4 first (tidecomb convert)",
			subwrite.ErrUnsupportedContainer, filepath.Ext(rel))
	}
	abs := filepath.Join(lib.Path, filepath.FromSlash(rel))
	if _, err := os.Stat(abs); err != nil {
		return Result{}, fmt.Errorf("transcribe: %s: %w", rel, err)
	}

	res, err := whisper.Transcribe(ctx, abs, whisper.Options{
		Model:             model,
		VADModel:          vadModel,
		Language:          opt.Language,
		Threads:           opt.Threads,
		OnProgress:        opt.OnProgress,
		NiceLevel:         opt.NiceLevel,
		SuppressNonSpeech: true,
	})
	if err != nil {
		return Result{}, err
	}
	out := Result{Cues: len(res.Cues), Language: res.Language}
	if len(res.Cues) == 0 {
		// Nothing was said, or nothing was heard. Rewriting a possibly
		// multi-gigabyte file to add an empty track helps nobody, and
		// leaving the bytes alone means a later re-run costs only the
		// transcription again.
		return out, nil
	}

	// Structurally identical types across a deliberate package boundary —
	// the engine and the storage do not import each other, so the
	// conversion is explicit here rather than implied by a shared type.
	cues := make([]subwrite.Cue, len(res.Cues))
	for i, c := range res.Cues {
		cues[i] = subwrite.Cue(c)
	}
	if err := subwrite.Write(ctx, abs, cues, subwrite.Options{Language: res.Language}); err != nil {
		return out, err
	}
	out.Written = true

	// Mandatory, and mandatory *here* rather than left to the caller: the
	// mux changed size, mtime and csig, so until this runs the record
	// describes bytes that no longer exist — the file reads as new to the
	// next scan, and a later `mv` of it would lose the record id along with
	// every collection membership keyed on it.
	//
	// RefreshFile is the same call the server already makes after a chapter
	// or tag edit, which rewrite the file in place exactly as this does. No
	// MoveFile is needed, unlike reindexConverted: the path has not changed.
	if _, _, err := scan.RefreshFile(ctx, s, lib, fileID); err != nil {
		return out, fmt.Errorf("%w: %w", ErrWrittenNotIndexed, err)
	}
	return out, nil
}
