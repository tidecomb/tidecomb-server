// Finished-job history (TC-0152,
// TC-0135).
//
// The Job Queue shipped live-only: a job that finished simply vanished from
// GET /api/jobs, so a smart cut that ended before its log was read left no
// trace at all. This keeps one persisted summary row per finished job
// (db.JobHistory) for an admin-set number of days, returns it beside the
// live list, and lets a user with write access clear it.
//
// Capture stays inside each registry, not in a shared base type — the same
// posture jobs.go's header takes for snapshot(). Each registry gains one
// onDone hook, fired from finish() (and, for the three that forget a
// cancelled job outright — install, transcribe, cut — from cancel(), since
// finish() is a no-op for them afterwards). The hook is called after the
// registry's own lock is released: it writes to SQLite, and holding a
// registry lock across that would stall every status poll behind the writer.
//
// Deliberately not resumable run state. A row is written only once a job has
// stopped, so nothing here answers "what was in flight when the server went
// down" — that is the separate, still-unplanned persisted jobs table.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// jobActor is who started a job, captured at begin() and carried to its
// history row. It is display attribution only — visibility and Clear stay
// gated on library access (canSeeJob/canCancelJob), never on "who started
// it", so a library's other admins can manage a job they did not start.
type jobActor struct {
	UserID   string // users.id, "" for the static token / open mode / the scheduler
	Username string
	// Scheduled marks the maintenance scheduler's own scans, the one start
	// site with no request and so no caller at all.
	Scheduled bool
}

// actorOf is the actor for a request's caller. While impersonating, that is
// the impersonated user — the same identity every other per-request check
// already acts as.
func actorOf(id identity) jobActor {
	return jobActor{UserID: id.userID, Username: id.username}
}

// scheduledActor starts every scan the scheduler runs.
var scheduledActor = jobActor{Scheduled: true}

// historyHook receives a finished job. nil in a registry built directly by a
// test, which is why record checks.
type historyHook func(db.JobHistory)

func (h historyHook) record(e db.JobHistory) {
	if h != nil {
		h(e)
	}
}

// jobOutcome maps how a job stopped onto its history state. cancelled is
// the registry's own flag for the three batch passes, whose worker turns a
// cancel into skipped items rather than an error; a context.Canceled error
// is the same thing arriving the other way (a shutdown, or a registry that
// passes ctx.Err() through). A cancel is not a fault, so it carries no error.
func jobOutcome(err error, cancelled bool) (state, msg string) {
	switch {
	case cancelled || errors.Is(err, context.Canceled):
		return db.JobStateCancelled, ""
	case err != nil:
		return db.JobStateFailed, err.Error()
	default:
		return db.JobStateCompleted, ""
	}
}

// historyFrom builds a history row from a job's own live view — the same
// jobView its registry's snapshot() produces, so the id, kind, title and
// library scope a history row carries can never drift from what the live
// list showed for the same job.
func historyFrom(v jobView, by jobActor, state, errMsg string, finishedAt, failed int64, summary any) db.JobHistory {
	h := db.JobHistory{
		JobID: v.ID, Kind: v.Kind, Title: v.Title, State: state,
		Library: v.Library, Libraries: v.Libraries,
		UserID: by.UserID, Username: by.Username, Origin: db.JobOriginUser,
		StartedAt: v.StartedAt, FinishedAt: finishedAt,
		Done: v.Done, Total: v.Total, Failed: failed, Error: errMsg,
	}
	if by.Scheduled {
		h.Origin = db.JobOriginSchedule
	}
	if finishedAt == 0 {
		h.FinishedAt = time.Now().Unix()
	}
	if summary != nil {
		if b, err := json.Marshal(summary); err == nil && string(b) != "null" {
			h.Summary = string(b)
		}
	}
	return h
}

// recordJob persists one finished job, unless history is turned off. Run
// under a fresh bounded context rather than s.ctx: a job that stopped
// because the server is shutting down is exactly one worth remembering, and
// s.ctx is already cancelled by then.
func (s *Server) recordJob(h db.JobHistory) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 5*time.Second)
	defer cancel()
	if enabled, _ := s.store.JobHistoryRetention(ctx); !enabled {
		return
	}
	if _, err := s.store.AddJobHistory(ctx, h); err != nil {
		slog.Warn("recording job history failed", "job", h.JobID, "err", err)
	}
}

// maxJobHistoryRows bounds one GET /api/jobs response. Retention is by age,
// so a busy week could hold more rows than any page wants to render; the
// newest are the ones anyone is looking for.
const maxJobHistoryRows = 500

// jobHistoryView is one finished job on the wire. Kind/Title/Library/
// Libraries match jobView so a client renders both lists with one row
// component; JobID is the live id the job ran under, for matching a job
// that just left the live list to the history row that replaced it.
type jobHistoryView struct {
	ID         int64    `json:"id"`
	JobID      string   `json:"job_id"`
	Kind       string   `json:"kind"`
	Title      string   `json:"title"`
	State      string   `json:"state"`
	Library    string   `json:"library,omitempty"`
	Libraries  []string `json:"libraries,omitempty"`
	Done       int64    `json:"done,omitempty"`
	Total      int64    `json:"total,omitempty"`
	Failed     int64    `json:"failed,omitempty"`
	StartedAt  int64    `json:"started_at"`
	FinishedAt int64    `json:"finished_at"`
	// StartedBy is the username as of the run; empty with Scheduled false
	// means no account started it (the static token, open mode).
	StartedBy string `json:"started_by,omitempty"`
	Scheduled bool   `json:"scheduled,omitempty"`
	// Error and Summary are withheld unless the caller could also clear
	// the row (canCancelJob): both routinely carry library paths — a
	// batch's per-file skip/fail list, an ffmpeg message — which is the
	// same reason current_file is gated on canWrite.
	Error   string          `json:"error,omitempty"`
	Summary json.RawMessage `json:"summary,omitempty"`
	// HasLog says GET /api/jobs/history/{id}/log has saved output to
	// return (only encode keeps any). Shown to anyone who can see the row:
	// it names nothing, and the route applies the stricter gate itself.
	HasLog bool `json:"has_log"`
}

// historyLibraries is jobLibraries for a stored row.
func historyLibraries(h db.JobHistory) []string {
	libs := h.Libraries
	if h.Library != "" {
		libs = append([]string{h.Library}, libs...)
	}
	return libs
}

// jobHistoryFor lists the finished jobs id may see, within the retention
// window. live is the running list the same response carries: a job that
// finished between the two reads would otherwise appear in both, so a row
// matching a still-listed live job (same id, same start) is dropped.
func (s *Server) jobHistoryFor(ctx context.Context, id identity, live []jobView) ([]jobHistoryView, error) {
	out := []jobHistoryView{}
	enabled, days := s.store.JobHistoryRetention(ctx)
	if !enabled {
		return out, nil
	}
	since := time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
	rows, err := s.store.ListJobHistory(ctx, since, maxJobHistoryRows)
	if err != nil {
		return out, err
	}
	running := map[string]int64{}
	for _, j := range live {
		running[j.ID] = j.StartedAt
	}
	for _, h := range rows {
		libs := historyLibraries(h)
		if !canSeeJob(id, libs) {
			continue
		}
		if started, ok := running[h.JobID]; ok && started == h.StartedAt {
			continue
		}
		v := jobHistoryView{
			ID: h.ID, JobID: h.JobID, Kind: h.Kind, Title: h.Title, State: h.State,
			Library: h.Library, Libraries: h.Libraries,
			Done: h.Done, Total: h.Total, Failed: h.Failed,
			StartedAt: h.StartedAt, FinishedAt: h.FinishedAt,
			StartedBy: h.Username, Scheduled: h.Origin == db.JobOriginSchedule,
			HasLog: h.HasLog,
		}
		if canCancelJob(id, h.Kind, libs) {
			v.Error = h.Error
			if h.Summary != "" {
				v.Summary = json.RawMessage(h.Summary)
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// handleJobHistoryLog returns one finished job's saved output
// (job_history_log) — the persisted counterpart of handleJobLog, in the
// same shape: text/plain, no-store, refused while impersonating. Gated like
// the row's error and summary (canCancelJob), since the output names paths
// from the libraries the job touched. Every miss is 404 — no such row,
// outside the retention window, not visible, not manageable, or a row that
// kept no output — so the route never confirms a row the caller could not
// read the output of.
func (s *Server) handleJobHistoryLog(w http.ResponseWriter, r *http.Request) {
	if caller(r).impersonated {
		jsonError(w, http.StatusForbidden, "stop impersonating to read a job's log")
		return
	}
	id := caller(r)
	ctx := r.Context()
	historyID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		jsonError(w, http.StatusNotFound, "job not found")
		return
	}
	row, ok := s.visibleHistoryRow(ctx, historyID)
	if !ok {
		jsonError(w, http.StatusNotFound, "job not found")
		return
	}
	libs := historyLibraries(row)
	if !canSeeJob(id, libs) || !canCancelJob(id, row.Kind, libs) {
		jsonError(w, http.StatusNotFound, "job not found")
		return
	}
	out, err := s.store.JobHistoryLog(ctx, historyID)
	if errors.Is(err, db.ErrNoJobLog) {
		jsonError(w, http.StatusNotFound, "this job kept no output")
		return
	}
	if err != nil {
		s.internalError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(out))
}

// visibleHistoryRow finds one history row inside the retention window —
// the same window jobHistoryFor lists from, so the log route cannot reach
// a row the list no longer shows because history_prune has not run yet.
func (s *Server) visibleHistoryRow(ctx context.Context, historyID int64) (db.JobHistory, bool) {
	enabled, days := s.store.JobHistoryRetention(ctx)
	if !enabled {
		return db.JobHistory{}, false
	}
	h, ok, err := s.store.GetJobHistory(ctx, historyID)
	if err != nil || !ok {
		return db.JobHistory{}, false
	}
	since := time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
	return h, h.FinishedAt >= since
}

// jobHistoryClearResponse is DELETE /api/jobs/history's body.
type jobHistoryClearResponse struct {
	Removed int64 `json:"removed"`
}

// handleJobHistoryClear drops every finished job the caller may manage —
// the web page's Clear and the Apple client's "Remove finished". Managing
// is the same bar as cancelling (canCancelJob: write access on every
// library the job touched, global admin for an install), not "started it
// yourself". Rows the caller can see but not manage are left for someone
// who can, and rows they cannot see are untouched either way.
func (s *Server) handleJobHistoryClear(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	ctx := r.Context()
	rows, err := s.store.ListJobHistory(ctx, 0, 0)
	if err != nil {
		s.internalError(w, err)
		return
	}
	var ids []int64
	for _, h := range rows {
		libs := historyLibraries(h)
		if canSeeJob(id, libs) && canCancelJob(id, h.Kind, libs) {
			ids = append(ids, h.ID)
		}
	}
	n, err := s.store.DeleteJobHistory(ctx, ids)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if n > 0 {
		slog.Info("job history cleared", "removed", n, "user", id.username)
	}
	writeJSON(w, jobHistoryClearResponse{Removed: n})
}

// historyPruneFreq: daily, because the retention is set in days — the read
// path already filters by age, so this only keeps the table from holding
// rows nobody can be shown.
const historyPruneFreq = sessionSweepFreq

// runHistoryPrune trims job_history to the configured retention, or clears
// it when history is turned off.
func (m *maintenance) runHistoryPrune(ctx context.Context) error {
	_, err := m.srv.pruneJobHistory(ctx, m.now())
	return err
}

// pruneJobHistory applies the retention as of now. Shared by the scheduled
// job and by the settings PATCH that turns history off or shortens it, so a
// change takes effect immediately rather than at the next maintenance hour.
func (s *Server) pruneJobHistory(ctx context.Context, now time.Time) (int64, error) {
	enabled, days := s.store.JobHistoryRetention(ctx)
	cutoff := now.Add(-time.Duration(days) * 24 * time.Hour).Unix()
	if !enabled {
		cutoff = math.MaxInt64
	}
	return s.store.PruneJobHistory(ctx, cutoff)
}
