// Background batch application of a video encoding profile over a
// selection.
//
// Modelled on transcribebatchjob.go, not convertjob.go's parallel worker
// pool: a re-encode is priced against fallbacks.acquireEncode's
// --transcode-sessions budget (video cutter item finding 12), the same
// one live playback fallback and the one-shot download transcode already
// draw from, so running several at once from this job would not finish
// the selection any sooner — it would only make every live viewer's
// fallback session compete with it. Strictly serial, like the batch
// transcription pass, and cancelable for the same reason: a re-encode is
// the slowest bulk action this product now offers (video cutter item
// stage 3's real-use report measured a lossless *cut* — far cheaper than
// a full re-encode — at minutes per file on real footage), so a pass over
// any real selection can run far longer than anyone wants to sit and
// watch.
package server

import (
	"context"
	"math"
	"sync"
	"time"
)

// Encode-apply job states, in the same vocabulary as every other job
// tracker (convertjob.go, transcribebatchjob.go).
const (
	encodeApplyStateRunning = "running"
	encodeApplyStateIdle    = "idle"
)

// encodeApplyResult tallies one pass, in the same shape every other bulk
// action already reports theirs in.
type encodeApplyResult struct {
	Requested int         `json:"requested"`
	Applied   int         `json:"applied"`
	Skipped   []batchItem `json:"skipped"`
	Failed    []batchItem `json:"failed"`
	// Notes names, per applied file, the streams the encode dropped because
	// no MP4 can carry them, and the audio kept (mediainfo.DropNote) — the same wording the
	// plan showed beforehand, now from the apply's own probe. Omitted when
	// nothing was dropped.
	Notes []batchItem `json:"notes,omitempty"`
	// NewID/NewPath are set only when this pass ran a single-file
	// save-as-new encode (resolveEncodeApply only allows save_as_new for a
	// selection of exactly one file) and it succeeded — the id/path of the
	// second record ApplyProfileFile minted, since nothing else in this
	// result names it and the client needs it to navigate to the new file.
	NewID   string `json:"new_id,omitempty"`
	NewPath string `json:"new_path,omitempty"`
}

// encodeApplyJob is the current or most recent pass, as the API reports
// it. Copied out under the tracker's lock before being marshalled, so a
// handler never serializes a struct the worker is writing.
type encodeApplyJob struct {
	ProfileID    string `json:"profile_id"`
	ProfileName  string `json:"profile_name"`
	Codec        string `json:"codec"`         // the stored profile's own; never overridable per run
	AudioBitrate string `json:"audio_bitrate"` // resolved (override or profile default)
	CRF          int    `json:"crf"`           // resolved (override or profile default)
	State        string `json:"state"`
	Done         int    `json:"done"`
	Total        int    `json:"total"`
	StartedAt    int64  `json:"started_at"`
	FinishedAt   int64  `json:"finished_at,omitempty"`
	// CurrentFile is the id of the file being encoded right now — surfaced
	// so the dashboard can show "Now encoding: <path>" the same way
	// transcribeBatchJob.CurrentFile does, since one file here can take
	// minutes on its own.
	CurrentFile string             `json:"current_file,omitempty"`
	Result      *encodeApplyResult `json:"result,omitempty"`
	Error       string             `json:"error,omitempty"` // a structural failure, not a per-file one
	Libraries   []string           `json:"libraries,omitempty"`
	// QualityCheck is the vidqc level this pass runs after its one file
	// commits ("default" | "quick"), empty when the check is off. Only a
	// single-file pass can carry one (resolveEncodeApply).
	QualityCheck string `json:"quality_check,omitempty"`
	// Phase is "encoding", or "quality_check" while the check runs — so a
	// client can say "Checking quality…" with an indeterminate bar, since
	// vidqc reports no progress of its own.
	Phase  string             `json:"phase,omitempty"`
	cancel context.CancelFunc // unexported: never marshalled

	// log is the ffmpeg output ring buffer for the file currently
	// encoding, fed live by remux.Spec.OnOutput (job-queue item stage 2)
	// via appendLog below — the job detail page's log
	// (job-queue item stage 5). Unexported: never marshalled, same as
	// cancel.
	log *jobLog
	// filePercent is how far into the *current* file's encode ffmpeg has
	// reported getting, via OnProgress -> fileProgress below — 0 whenever
	// no file is mid-encode (between files, or the duration is unknown).
	// Folded into snapshot()'s Percent so the bar advances within a file
	// rather than only jumping once per completed file, which is all
	// Done/Total alone could show. Unexported for the same reason: this is
	// finer-grained bookkeeping the wire struct doesn't need a field for.
	filePercent int

	by jobActor // who started it, for job history
	// cancelled records that cancel() stopped this pass — the worker turns
	// a cancel into skipped files and finishes without an error, so this
	// is the only way the history row can say "cancelled".
	cancelled bool
	// encodeTime sums each applied file's remux time (addEncodeTime), for
	// the summary's encode_seconds. Not the job's own wall time: that also
	// holds probes, commits and reindexing — and, once the quality check
	// lands, the check itself, which is why the two are reported apart.
	encodeTime time.Duration
	// qc is the quality check's outcome once it has run (setQualityCheck-
	// Result); nil with QualityCheck set means it never ran, which finish
	// records as "skipped".
	qc *qualityCheckSummary
}

// encodeApplySummary is an encode pass's job-history summary: the settings
// it ran with (resolved, as begin recorded them) and its tally.
type encodeApplySummary struct {
	ProfileID    string `json:"profile_id"`
	ProfileName  string `json:"profile_name"`
	Codec        string `json:"codec"`
	CRF          int    `json:"crf"`
	AudioBitrate string `json:"audio_bitrate"`
	// EncodeSeconds is the ffmpeg time summed over the files the pass
	// applied — the encode's own share of the row's started_at..finished_at
	// span, which on its own cannot say which phase took the time.
	EncodeSeconds float64            `json:"encode_seconds"`
	Result        *encodeApplyResult `json:"result,omitempty"`
	// QualityCheck is present only when the pass asked for one: its level,
	// status, and the check's own time (apart from EncodeSeconds, the other
	// half of the row's span). Never a score — the report is the saved
	// output. A failed check does not fail the pass or count in Failed.
	QualityCheck *qualityCheckSummary `json:"quality_check,omitempty"`
}

// encodeApplyBatch tracks the one pass allowed at a time — server-wide,
// like converter and transcribeBatch: several passes at once would not
// finish sooner, only compete with each other and with every live
// fallback session for the same --transcode-sessions budget.
type encodeApplyBatch struct {
	mu     sync.Mutex
	job    *encodeApplyJob
	onDone historyHook // jobhistory.go
}

func newEncodeApplyBatch() *encodeApplyBatch { return &encodeApplyBatch{} }

// begin registers a running pass unless one is already running. The
// returned context is derived from parent so cancel (below) can stop the
// worker; ok reports whether the slot was claimed.
func (b *encodeApplyBatch) begin(parent context.Context, profileID, profileName, codec, audioBitrate string, crf, total int, libs []string, by jobActor) (ctx context.Context, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil && b.job.State == encodeApplyStateRunning {
		return nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	b.job = &encodeApplyJob{
		ProfileID: profileID, ProfileName: profileName, Codec: codec,
		AudioBitrate: audioBitrate, CRF: crf,
		State: encodeApplyStateRunning, Phase: encodePhaseEncoding, Total: total, Libraries: libs,
		StartedAt: time.Now().Unix(), cancel: cancel, log: newJobLog(), by: by,
	}
	return ctx, true
}

// Encode job phases (encodeApplyJob.Phase, jobView.Phase).
const (
	encodePhaseEncoding     = "encoding"
	encodePhaseQualityCheck = "quality_check"
)

// setQualityCheckLevel records that this pass runs the quality check at
// level after its file commits. Called by the start handler between begin
// and launching the worker.
func (b *encodeApplyBatch) setQualityCheckLevel(level string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil {
		b.job.QualityCheck = level
	}
}

// setPhase moves the running pass between encoding and the quality check.
// Entering the check also drops the in-file percentage: the encode is
// over, and Done is deliberately not advanced until the check ends, so the
// bar does not sit at 100% while the check is still running.
func (b *encodeApplyBatch) setPhase(phase string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil {
		b.job.Phase = phase
		b.job.filePercent = 0
	}
}

// setQualityCheckResult records how the check went, for the summary.
func (b *encodeApplyBatch) setQualityCheckResult(sum qualityCheckSummary) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil {
		b.job.qc = &sum
	}
}

// progress records how many files are done and which one, if any, is
// running right now. filePercent always resets here: progress is called
// exactly at the boundary between files (starting the next one, or
// finishing the last), so there is never a partial file to report at the
// instant it runs.
func (b *encodeApplyBatch) progress(done int, currentFile string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil {
		b.job.Done = done
		b.job.CurrentFile = currentFile
		b.job.filePercent = 0
	}
}

// appendLog feeds one line of live ffmpeg output into the running job's
// log — remux.Spec.OnOutput's destination, wired at this batch's one
// ApplyProfileFile call site (encodeapply.go). The job pointer is read
// under the batch's own lock and then released before appending, since
// jobLog owns its own lock and appending is what a busy ffmpeg process
// calls often.
func (b *encodeApplyBatch) appendLog(line string) {
	b.mu.Lock()
	job := b.job
	b.mu.Unlock()
	if job != nil && job.log != nil {
		job.log.append(line)
	}
}

// addEncodeTime adds one applied file's remux time to the pass's total.
func (b *encodeApplyBatch) addEncodeTime(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil {
		b.job.encodeTime += d
	}
}

// fileProgress records how far into the current file's encode ffmpeg has
// reported getting — remux.Spec.OnProgress's (via
// scan.ApplyProfileOptions.OnProgress) destination. duration <= 0 means
// unknown (the same convention remux.Spec.Duration uses) and is left
// unreported rather than guessed at.
func (b *encodeApplyBatch) fileProgress(sec, duration float64) {
	if duration <= 0 {
		return
	}
	pct := int(sec / duration * 100)
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil {
		b.job.filePercent = pct
	}
}

// logTail returns up to n of the most recent lines from the current (or
// last) pass's log — empty when there has never been one. Used by
// jobs.go's GET /api/jobs/{id}/log.
func (b *encodeApplyBatch) logTail(n int) string {
	b.mu.Lock()
	job := b.job
	b.mu.Unlock()
	if job == nil || job.log == nil {
		return ""
	}
	return job.log.tail(n)
}

// finish marks the pass done, recording its tally (and, for a failure
// that stopped the whole pass rather than one file, its error), and hands
// the outcome to job history once the lock is released, with the whole
// pass's output. encode is the one kind that saves its log
// (job_history_log): the ring is one buffer for the whole pass, never reset
// between files, so its contents at finish are everything the job printed
// — normally near-empty at ffmpeg's -v error, and the place the vidqc
// quality check's report will be read from.
func (b *encodeApplyBatch) finish(res *encodeApplyResult, err error) {
	b.mu.Lock()
	if b.job == nil {
		b.mu.Unlock()
		return
	}
	j := b.job
	j.State = encodeApplyStateIdle
	j.FinishedAt = time.Now().Unix()
	j.CurrentFile = ""
	j.Phase = ""
	j.Result = res
	if err != nil {
		j.Error = err.Error()
	}
	var failed int64
	if res != nil {
		failed = int64(len(res.Failed))
	}
	state, msg := jobOutcome(err, j.cancelled)
	h := historyFrom(j.view(), j.by, state, msg, j.FinishedAt, failed, encodeApplySummary{
		ProfileID: j.ProfileID, ProfileName: j.ProfileName, Codec: j.Codec,
		CRF: j.CRF, AudioBitrate: j.AudioBitrate, Result: res,
		EncodeSeconds: math.Round(j.encodeTime.Seconds()*10) / 10,
		QualityCheck:  j.qualityCheckOutcome(),
	})
	if j.log != nil {
		out := j.log.saved(maxSavedJobLogBytes)
		h.Log = &out
	}
	hook := b.onDone
	b.mu.Unlock()
	hook.record(h)
}

// qualityCheckOutcome is the summary's quality_check: nil when the pass
// never asked for one, "skipped" when it asked but the check never ran —
// the encode was refused, failed, or never reached (cancelled first).
func (j *encodeApplyJob) qualityCheckOutcome() *qualityCheckSummary {
	if j.QualityCheck == "" {
		return nil
	}
	if j.qc != nil {
		qc := *j.qc
		return &qc
	}
	return &qualityCheckSummary{Level: j.QualityCheck, Status: qcSkipped}
}

// status returns a copy of the current or last pass.
func (b *encodeApplyBatch) status() (encodeApplyJob, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job == nil {
		return encodeApplyJob{}, false
	}
	j := *b.job
	j.cancel = nil
	return j, true
}

// running reports whether a pass is in flight.
func (b *encodeApplyBatch) running() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.job != nil && b.job.State == encodeApplyStateRunning
}

// runningFor reports whether a pass is in flight that may rewrite files in
// this library — the same question converter.runningFor and
// transcribeBatch.runningFor answer for their own passes, asked here so a
// scan can refuse for the same reason: a walk mid-pass would race this one
// on the same records (see libraries.go's handleLibraryScan). Deliberately
// not also wired into scheduler.go's own automatic runScan — that check
// today only guards against converts.runningFor and does not check
// transcribeBatch either, so adding it only here would be inconsistent
// rather than complete; closing that gap for every bulk writer at once is
// a separate change, not this stage's to make.
func (b *encodeApplyBatch) runningFor(library string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job == nil || b.job.State != encodeApplyStateRunning {
		return false
	}
	for _, l := range b.job.Libraries {
		if l == library {
			return true
		}
	}
	return false
}

// cancel stops an in-flight pass, reporting whether there was one. Every
// file already encoded stays encoded — ApplyProfileFile only retires the
// original and renames the result into place after ffmpeg has already
// succeeded — so cancelling never loses work, it only stops starting more
// of it.
func (b *encodeApplyBatch) cancel() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job == nil || b.job.State != encodeApplyStateRunning {
		return false
	}
	b.job.cancelled = true
	b.job.cancel()
	return true
}

// snapshot copies the running pass, if any, into the shared job-queue
// shape (jobs.go).
func (b *encodeApplyBatch) snapshot() []jobView {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job == nil || b.job.State != encodeApplyStateRunning {
		return nil
	}
	return []jobView{b.job.view()}
}

// view is this pass in the shared job-queue shape — snapshot's copy while
// it runs, and the base of its history row once it finishes.
func (j *encodeApplyJob) view() jobView {
	title := "Batch encode"
	if j.ProfileName != "" {
		title = "Batch encode: " + j.ProfileName
	}
	// percentOf alone only advances once per completed file; folding in
	// filePercent (stage 5's live in-file progress, fed by fileProgress
	// above) lets the bar move within the file currently encoding too,
	// whenever ffmpeg is reporting real progress against a known duration.
	// It only ever raises the coarse value, never lowers it, and stays
	// capped at 100.
	percent := percentOf(int64(j.Done), int64(j.Total))
	if j.Total > 0 && j.filePercent > 0 {
		if finer := (j.Done*100 + j.filePercent) / j.Total; finer > percent {
			percent = finer
		}
		if percent > 100 {
			percent = 100
		}
	}
	return jobView{
		ID:          "encode:global",
		Kind:        "encode",
		Title:       title,
		State:       j.State,
		Libraries:   j.Libraries,
		Done:        int64(j.Done),
		Total:       int64(j.Total),
		Percent:     percent,
		CurrentFile: j.CurrentFile,
		Phase:       j.Phase,
		StartedAt:   j.StartedAt,
		Cancellable: true,
	}
}
