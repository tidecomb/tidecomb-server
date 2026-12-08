package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
)

// The one artwork run allowed at a time, server-wide (TC-0228 stage 5):
// either a bulk lookup over a selection (POST /api/artwork/lookups) or the
// Album art page's "Apply chosen" (POST /api/artwork/results/apply). Both
// share this one slot because both talk to the catalogs, whose rate limits
// are per IP, i.e. per server: two runs at once would not finish sooner,
// only share the same pace. Its own registry, like every other kind (see
// jobs.go's header; a shared base type was rejected at transcribejob.go).
//
// Job id artwork:global, kind "artwork". Its Libraries are the libraries
// it may write, so the Job Queue's see/cancel rules (canSeeJob,
// canCancelJob) apply unchanged.

// Run modes.
const (
	artworkModeLookup = "lookup" // look a selection up, apply at or above the tier
	artworkModeApply  = "apply"  // apply candidates a user chose on the Album art page
)

// Why a run stopped early without failing (Revision §5: a stop, not a
// failure; everything applied stays applied).
const (
	artworkStopRateLimit = "rate_limit" // a catalog kept refusing after the backoff
	artworkStopTurnedOff = "turned_off" // the admin turned lookups off mid-run
)

// lookupSecondsPerGroup is the estimate's pace before a run has measured its
// own: one iTunes request per group at the iTunes interval (Revision §5,
// "about 20 lookups a minute"). An album group that misses costs an artist
// search and a discography lookup more; a group applied costs one picture.
const lookupSecondsPerGroup = 3

// artworkRunResult is a run's tally: the job's result while it runs and its
// history summary once it stops. Groups are lookup groups (an album, or a
// single); the file counts say what happened to the files in them.
type artworkRunResult struct {
	Run    string `json:"run"`
	Mode   string `json:"mode"`
	Accept string `json:"accept,omitempty"`
	// Of the selection: files that are not audio, that already have a
	// picture, in libraries the caller cannot write (counted, not failed:
	// Revision §1), and that already have a results row (left out unless
	// "again").
	Selected        int `json:"selected"`
	NotAudio        int `json:"not_audio"`
	HasArtwork      int `json:"has_artwork"`
	OtherLibraries  int `json:"other_libraries"`
	AlreadyLookedUp int `json:"already_looked_up"`
	// Files is what the run took on; Groups the groups they formed.
	Files  int `json:"files"`
	Groups int `json:"groups"`
	// Per group: a candidate applied, left to review (found below the
	// tier, or the tier is ask), nothing found, or the lookup failed.
	Applied  int `json:"applied"`
	Review   int `json:"review"`
	Nothing  int `json:"nothing"`
	Failed   int `json:"failed"`
	LookedUp int `json:"looked_up"` // files looked up so far
	// Per file: written, refused by a gate or a write, and never reached
	// because the run stopped.
	AppliedFiles int `json:"applied_files"`
	Refused      int `json:"refused"`
	NotReached   int `json:"not_reached"`
	// Stopped is set when the run stopped early without failing:
	// artworkStopRateLimit (RateLimited names the host) or
	// artworkStopTurnedOff. Message is the sentence a client shows.
	Stopped     string `json:"stopped,omitempty"`
	RateLimited string `json:"rate_limited,omitempty"`
	Message     string `json:"message,omitempty"`
	// Guard is set when a record guard tripped, which stops the run.
	Guard *artworkRunGuard `json:"guard,omitempty"`
}

// artworkRunGuard is a guard trip: which file, after which write, and the
// difference.
type artworkRunGuard struct {
	File string        `json:"file"`
	Step string        `json:"step"`
	Diff []guardChange `json:"diff"`
}

// notAppliedItem is a file the run did not apply, for the saved output.
type notAppliedItem struct {
	id, reason string
}

type artworkJob struct {
	State string `json:"state"`
	Run   string `json:"run"`
	Mode  string `json:"mode"`
	// Done and Total count groups (rows, for an apply run).
	Done       int   `json:"done"`
	Total      int   `json:"total"`
	StartedAt  int64 `json:"started_at"`
	FinishedAt int64 `json:"finished_at,omitempty"`
	// EstimateSeconds is how long the rest should take: the run's own pace
	// once it has one, else lookupSecondsPerGroup a group.
	EstimateSeconds int64             `json:"estimate_seconds"`
	CurrentFile     string            `json:"current_file,omitempty"`
	Libraries       []string          `json:"libraries,omitempty"`
	Result          *artworkRunResult `json:"result,omitempty"`
	Error           string            `json:"error,omitempty"`

	notApplied []notAppliedItem
	cancel     context.CancelFunc
	by         jobActor
	cancelled  bool
}

type artworkRuns struct {
	mu     sync.Mutex
	job    *artworkJob
	onDone historyHook
	now    func() time.Time
}

func newArtworkRuns() *artworkRuns { return &artworkRuns{now: time.Now} }

// begin claims the slot unless a run is in flight.
func (b *artworkRuns) begin(parent context.Context, res *artworkRunResult, total int, libs []string, by jobActor) (context.Context, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil && b.job.State == transBatchStateRunning {
		return nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	b.job = &artworkJob{
		State: transBatchStateRunning, Run: res.Run, Mode: res.Mode, Total: total, Libraries: libs,
		StartedAt: b.now().Unix(), Result: res, cancel: cancel, by: by,
		EstimateSeconds: int64(total) * lookupSecondsPerGroup,
	}
	return ctx, true
}

// update changes the running job's tally under the lock.
func (b *artworkRuns) update(fn func(j *artworkJob)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil && b.job.State == transBatchStateRunning {
		fn(b.job)
	}
}

// progress records done groups, recomputing the estimate.
func (b *artworkRuns) progress(done int, current string) {
	b.update(func(j *artworkJob) {
		j.Done, j.CurrentFile = done, current
		left := int64(j.Total - done)
		if left < 0 {
			left = 0
		}
		elapsed := b.now().Unix() - j.StartedAt
		if done >= 5 && elapsed > 0 {
			j.EstimateSeconds = elapsed * left / int64(done)
		} else {
			j.EstimateSeconds = left * lookupSecondsPerGroup
		}
	})
}

func (b *artworkRuns) notApplied(id, reason string) {
	b.update(func(j *artworkJob) { j.notApplied = append(j.notApplied, notAppliedItem{id, reason}) })
}

// finish ends the run. err is a failure that ended it (a guard trip); a
// stop (rate limit, switch off) is not an error and lives in the result.
func (b *artworkRuns) finish(err error) {
	b.mu.Lock()
	if b.job == nil {
		b.mu.Unlock()
		return
	}
	j := b.job
	j.State = transBatchStateIdle
	j.FinishedAt = b.now().Unix()
	j.CurrentFile = ""
	j.EstimateSeconds = 0
	if err != nil {
		j.Error = err.Error()
	}
	state, msg := jobOutcome(err, j.cancelled)
	res := *j.Result
	h := historyFrom(j.view(), j.by, state, msg, j.FinishedAt, int64(res.Refused+res.Failed), res)
	out := savedNotApplied(j.notApplied)
	h.Log = &out
	hook := b.onDone
	b.mu.Unlock()
	hook.record(h)
}

// savedNotApplied is a run's saved output: one line per file not applied,
// by id (never a path or a title: the output is kept for days), with why.
func savedNotApplied(items []notAppliedItem) string {
	var sb strings.Builder
	for _, it := range items {
		fmt.Fprintf(&sb, "%s\t%s\n", it.id, it.reason)
		if sb.Len() > maxSavedJobLogBytes {
			break
		}
	}
	return sb.String()
}

// status copies the current or last run.
func (b *artworkRuns) status() (artworkJob, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job == nil {
		return artworkJob{}, false
	}
	j := *b.job
	j.cancel, j.notApplied = nil, nil
	if j.Result != nil {
		r := *j.Result
		j.Result = &r
	}
	return j, true
}

func (b *artworkRuns) cancel() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job == nil || b.job.State != transBatchStateRunning {
		return false
	}
	b.job.cancelled = true
	b.job.cancel()
	return true
}

func (b *artworkRuns) snapshot() []jobView {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job == nil || b.job.State != transBatchStateRunning {
		return nil
	}
	return []jobView{b.job.view()}
}

func (j *artworkJob) view() jobView {
	title := "Artwork lookup"
	if j.Mode == artworkModeApply {
		title = "Apply chosen artwork"
	}
	return jobView{
		ID: "artwork:global", Kind: "artwork", Title: title, State: j.State,
		Libraries: j.Libraries, Done: int64(j.Done), Total: int64(j.Total),
		Percent: percentOf(int64(j.Done), int64(j.Total)), CurrentFile: j.CurrentFile,
		StartedAt: j.StartedAt, Cancellable: true,
	}
}

// catalogName is how a stop message names a refusing host.
func catalogName(host string) string {
	switch {
	case host == "itunes.apple.com" || strings.HasSuffix(host, ".mzstatic.com"):
		return "iTunes"
	case host == "musicbrainz.org":
		return "MusicBrainz"
	case host == "coverartarchive.org" || host == "archive.org" || strings.HasSuffix(host, ".archive.org"):
		return "the Cover Art Archive"
	}
	return host
}

// rateLimitStop is Revision §5's sentence for a run a catalog stopped.
func rateLimitStop(rl *artlookup.RateLimitError, done, total int) string {
	return fmt.Sprintf("Stopped: %s is refusing requests (rate limit). %d of %d looked up; run again later on the rest.",
		catalogName(rl.Host), done, total)
}

func turnedOffStop(done, total int) string {
	return fmt.Sprintf("Stopped: online artwork lookup was turned off by the server's admin. %d of %d looked up.", done, total)
}
