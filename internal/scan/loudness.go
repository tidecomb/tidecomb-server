package scan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/loudness"
)

// loudnessWorkers is how many files are measured at once. Each is an ffmpeg
// reading a whole file, so the drive or the network is the limit, not the CPU.
const loudnessWorkers = 3

// LoudnessResult tallies one MeasureLoudness pass.
type LoudnessResult struct {
	Measured   int `json:"measured"`
	Silent     int `json:"silent"`
	Unreadable int `json:"unreadable"`
	// Skipped files were left with no record, for the next scan: the file
	// changed or could not be opened, or ffmpeg itself failed.
	Skipped int `json:"skipped"`
}

// Add folds another pass into r.
func (r *LoudnessResult) Add(o LoudnessResult) {
	r.Measured += o.Measured
	r.Silent += o.Silent
	r.Unreadable += o.Unreadable
	r.Skipped += o.Skipped
}

// measureLoudness is loudness.Measure, a variable so tests need no ffmpeg.
var measureLoudness = loudness.Measure

// MeasureLoudness measures every audio file in lib that has no loudness record,
// a few at a time, and stores each result as it comes: a pass that is cancelled
// keeps what it did, and the next one carries on from there. It never writes to a
// file. onProgress may be nil; it is called from one goroutine at a time.
//
// The caller checks loudness.Available first, and must not hold the server's
// scanGate: a pass over a large library takes the better part of an hour.
func MeasureLoudness(ctx context.Context, s *db.Store, lib config.Library, onProgress func(done, total int)) (LoudnessResult, error) {
	var res LoudnessResult
	files, err := s.LoudnessPending(ctx, lib.ID)
	if err != nil {
		return res, fmt.Errorf("listing files to measure: %w", err)
	}
	if onProgress == nil {
		onProgress = func(int, int) {}
	}
	onProgress(0, len(files))

	// The first database error stops the pass; everything else is one file's.
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	in := make(chan db.FileRow)
	var mu sync.Mutex
	var wg sync.WaitGroup
	done := 0
	for range min(loudnessWorkers, len(files)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range in {
				status, err := measureOne(ctx, s, lib, f)
				if err != nil {
					stop(err)
					return
				}
				mu.Lock()
				switch status {
				case db.LoudnessMeasured:
					res.Measured++
				case db.LoudnessSilent:
					res.Silent++
				case db.LoudnessUnreadable:
					res.Unreadable++
				default:
					res.Skipped++
				}
				done++
				onProgress(done, len(files))
				mu.Unlock()
			}
		}()
	}
feed:
	for _, f := range files {
		select {
		case in <- f:
		case <-ctx.Done():
			break feed
		}
	}
	close(in)
	wg.Wait()
	return res, context.Cause(ctx)
}

// measureOne measures one file and stores the result, returning the status it
// recorded, or "" when it recorded none. An error is one that stops the pass.
func measureOne(ctx context.Context, s *db.Store, lib config.Library, f db.FileRow) (string, error) {
	abs := filepath.Join(lib.Path, filepath.FromSlash(f.Path))
	if !asIndexed(abs, f) {
		return "", nil
	}
	r, err := measureLoudness(ctx, abs)
	if ctx.Err() != nil {
		return "", context.Cause(ctx)
	}
	// A drive unplugged part way fails ffmpeg, or ends the file early without
	// failing it. Neither says anything about the file.
	if !asIndexed(abs, f) {
		return "", nil
	}
	var l db.Loudness
	switch {
	case errors.Is(err, loudness.ErrUnreadable):
		slog.Info("loudness: not measurable", "library", lib.ID, "path", f.Path, "err", err)
		l.Status = db.LoudnessUnreadable
	case err != nil:
		slog.Warn("loudness: measuring failed", "library", lib.ID, "path", f.Path, "err", err)
		return "", nil
	case r.Silent:
		l.Status = db.LoudnessSilent
	default:
		i, p := tenth(r.Integrated), tenth(r.TruePeak)
		l = db.Loudness{Status: db.LoudnessMeasured, IntegratedLUFS: &i, TruePeakDBTP: &p}
	}
	stored, err := s.SetLoudness(ctx, f, l)
	if err != nil {
		if ctx.Err() != nil {
			return "", context.Cause(ctx)
		}
		return "", fmt.Errorf("recording loudness: %w", err)
	}
	if !stored {
		return "", nil
	}
	return l.Status, nil
}

// tenth rounds to the one decimal ffmpeg reports, without a negative zero.
func tenth(v float64) float64 { return math.Round(v*10)/10 + 0 }

// asIndexed reports whether the file at abs is the one f describes and can be
// read from end to end, as far as its first and last bytes show.
func asIndexed(abs string, f db.FileRow) bool {
	h, err := os.Open(abs)
	if err != nil {
		return false
	}
	defer h.Close()
	st, err := h.Stat()
	if err != nil || st.Size() != f.Size || st.ModTime().Unix() != f.Mtime {
		return false
	}
	if f.Size == 0 {
		return true
	}
	var b [1]byte
	for _, at := range []int64{0, f.Size - 1} {
		if _, err := h.ReadAt(b[:], at); err != nil && err != io.EOF {
			return false
		}
	}
	return true
}
