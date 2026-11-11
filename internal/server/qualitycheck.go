// The vidqc encode-quality check, run inside an encode job right after its
// one file is committed (vidqc quality-check item, stage 3).
//
// Rationale of record: TC-0154.
// The three rules the code below depends on:
//
//   - The check runs after the commit, against the retired original (in
//     place) or the untouched source (save-as-new), never before it: a
//     check held between the remux and the commit would leave the finished
//     encode in a .mmencode- temp file that remux.TempPrefixes sweeps away
//     if the server dies mid-check.
//   - A check never decides the encode's fate. Failed, cancelled or
//     skipped, it is reported in the summary's quality_check and in the
//     saved output; the file still counts as applied, and never as failed.
//   - The check holds the encode slot (fallbacks.acquireEncode) until it
//     finishes: a libvmaf pass decodes two video streams at once, at least
//     as heavy as the encode, and --transcode-sessions exists to protect
//     playback from exactly that.
package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/tidecomb/vidqc/check"
	"github.com/tidecomb/vidqc/encodequality"
)

// Quality-check levels, as the request spells them. They map directly onto
// vidqc's own efforts; "thorough" is deliberately not offered (422). The
// rates are vidqc's for a long file: it samples a short clip more densely
// (at least 300 / 100 frames, or every frame), so a phone clip's report
// has enough samples for its percentiles and lowest-moments list to mean
// something without the server exposing "thorough".
const (
	qcLevelDefault = "default" // vidqc Medium, ≈1 sample/s, ≥300 samples
	qcLevelQuick   = "quick"   // vidqc Quick, ≈1 sample every 3 s, ≥100 samples
)

// Quality-check outcomes, as encodeApplySummary.quality_check.status
// reports them.
const (
	qcCompleted = "completed"
	qcFailed    = "failed"
	qcCancelled = "cancelled"
	// qcSkipped: the check never ran because the encode itself did not
	// apply (refused, failed, or never reached).
	qcSkipped = "skipped"
)

// qcTop is how many problem areas the report lists — the CLI's own --top
// default. check.Options.Top's zero value means every flagged segment.
const qcTop = 3

// parseQualityCheckLevel validates the request's quality_check field. ""
// means off; anything other than the two levels is refused rather than
// silently run at a default.
func parseQualityCheckLevel(level string) (encodequality.Effort, bool) {
	switch level {
	case qcLevelDefault:
		return encodequality.Medium, true
	case qcLevelQuick:
		return encodequality.Quick, true
	}
	return 0, false
}

// qualityCheckSummary is encodeApplySummary.quality_check: how the check
// went and how long it took, and never a score (decision: the report is
// read from the saved output, not reduced to fields).
type qualityCheckSummary struct {
	Level   string  `json:"level"`
	Status  string  `json:"status"`
	Seconds float64 `json:"seconds"`
	Error   string  `json:"error,omitempty"`
}

// qualityChecker is the seam between the encode job and vidqc: the
// availability probe and the check itself. newQualityChecker wires the real
// ones; tests swap in fakes so the slot, skip and cancel rules can be pinned
// on a host with no libvmaf.
type qualityChecker struct {
	// available reports "" when the check can run, or the reason it
	// cannot — the text /summary's quality_check_unavailable_reason shows.
	available func() string
	run       func(ctx context.Context, opts check.Options, out io.Writer) (check.Report, error)
}

func newQualityChecker() qualityChecker {
	return qualityChecker{available: probeQualityCheckOnce(), run: check.Run}
}

// probeQualityCheckOnce runs vidqc's own tool check (ffmpeg, ffprobe, the
// libvmaf filter) the first time it is asked, and remembers the answer for
// the life of the process: `ffmpeg -filters` is a subprocess, and both
// clients ask on every Encode popup. Installing libvmaf therefore needs a
// server restart to be noticed, the same as installing ffmpeg does for
// every other feature that probes it.
//
// It cannot be a capability (the item's "libvmaf availability" finding):
// /api/version describes the API's shape, not what is installed, and
// ffmpeg without --enable-libvmaf is an ordinary Linux setup.
func probeQualityCheckOnce() func() string {
	var once sync.Once
	var reason string
	return func() string {
		once.Do(func() {
			err := check.Available()
			if err == nil {
				return
			}
			reason = qualityCheckReason(err)
			slog.Info("encode quality check unavailable", "reason", reason, "err", err)
		})
		return reason
	}
}

// qualityCheckReason turns check.Available's error into text for a user
// looking at the Encode popup. vidqc's own wording is written for someone
// at a terminal ("install ffmpeg … first", Homebrew advice), so the two
// common cases are restated in terms of the server; anything else passes
// through verbatim rather than being guessed at.
func qualityCheckReason(err error) string {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, lerr := exec.LookPath(tool); lerr != nil {
			return tool + " is not installed on the server"
		}
	}
	if strings.Contains(err.Error(), "libvmaf") {
		return "the server's ffmpeg was built without libvmaf"
	}
	return err.Error()
}

// lineWriter turns vidqc's io.Writer output into whole lines for the job
// log (appendLog), so the report streams into the live log as it is
// printed. A trailing partial line is held until the next newline or Flush.
// vidqc runs with Color false and ffmpeg's own \r-updated -stats line goes
// to Options.Stderr (left nil), so no carriage returns are expected here;
// one is trimmed anyway so a stray one cannot garble a saved line.
type lineWriter struct {
	emit func(string)
	buf  []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.emit(strings.TrimRight(string(w.buf[:i]), "\r"))
		w.buf = w.buf[i+1:]
	}
	return len(p), nil
}

// Flush emits any unterminated last line.
func (w *lineWriter) Flush() {
	if len(w.buf) > 0 {
		w.emit(strings.TrimRight(string(w.buf), "\r"))
		w.buf = nil
	}
}

// runQualityCheck compares the committed encode (encodedAbs) against the
// original it replaced or was saved beside (originalAbs), streaming vidqc's
// plain-text report into the job's log between a header and a footer so
// the saved output reads as two labelled phases. It never returns an
// error: every outcome is a qualityCheckSummary.
func (s *Server) runQualityCheck(ctx context.Context, level, originalAbs, encodedAbs string) qualityCheckSummary {
	sum := qualityCheckSummary{Level: level}
	effort, _ := parseQualityCheckLevel(level) // validated at the request

	emit := s.encodeApply.appendLog
	emit(fmt.Sprintf("=== Quality check (%s) ===", level))
	w := &lineWriter{emit: emit}
	start := time.Now()
	// WorkDir "" is a temp dir check.Run creates and removes itself, so the
	// per-frame JSON (never kept — see the item's "Out of scope") cannot
	// outlive the run whatever the outcome. Threads 0 is vidqc's own
	// default, unchanged until real timings say otherwise.
	_, err := s.qc.run(ctx, check.Options{
		Source: originalAbs, Encoded: encodedAbs,
		Effort: effort, Top: qcTop, Color: false,
	}, w)
	w.Flush()
	elapsed := time.Since(start)
	sum.Seconds = math.Round(elapsed.Seconds()*10) / 10

	took := formatElapsed(elapsed)
	switch {
	case err == nil:
		sum.Status = qcCompleted
		emit("=== Quality check completed in " + took + " ===")
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		sum.Status = qcCancelled
		emit("=== Quality check cancelled after " + took + " ===")
	default:
		sum.Status, sum.Error = qcFailed, err.Error()
		emit("=== Quality check failed after " + took + ": " + err.Error() + " ===")
		slog.Warn("encode quality check failed", "elapsed", elapsed, "err", err)
	}
	return sum
}

// formatElapsed renders a duration the way the saved output's footer reads
// it: "1m 40s", "12s", "1h 3m 5s".
func formatElapsed(d time.Duration) string {
	d = d.Round(time.Second)
	h, m, sec := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh %dm %ds", h, m, sec)
	case m > 0:
		return fmt.Sprintf("%dm %ds", m, sec)
	}
	return fmt.Sprintf("%ds", sec)
}
