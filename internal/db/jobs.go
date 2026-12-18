package db

import (
	"context"
	"time"
)

// Maintenance job names, as stored in job_runs.job. Per-library jobs are
// scoped to a library id; server-wide jobs use the empty scope.
const (
	JobScan         = "scan"          // per-library: the cheap-tier index scan
	JobLogPrune     = "log_prune"     // per-library: apply diagnostics retention
	JobTempSweep    = "temp_sweep"    // per-library: remove orphaned remux temps
	JobSessionSweep = "session_sweep" // global: delete expired sessions
	JobThumbEvict   = "thumb_evict"   // global: evict stale/orphan thumbnails
	JobUploadSweep  = "upload_sweep"  // global: reclaim abandoned upload sessions
	JobHistoryPrune = "history_prune" // global: trim finished-job history to its retention
	JobArtworkPrune = "artwork_prune" // global: drop expired, over-cap and orphaned artwork lookup results
	JobAnalyze      = "analyze"       // global: refresh the query planner's statistics (see Store.Analyze)
)

// GlobalScope is the job_runs.scope of a job that belongs to no library.
const GlobalScope = ""

// A JobRun records the last attempt at one maintenance job.
type JobRun struct {
	Scope   string // library id, or GlobalScope
	Job     string
	LastRun time.Time // when the attempt started; zero if never
	LastOK  time.Time // when it last succeeded; zero if never
	LastErr string    // "" when the last attempt succeeded
}

// JobRunKey identifies a job run in the map returned by JobRuns. The
// separator cannot occur in a library id (see config.MaxIDLen and idRe), so
// the two fields cannot collide.
func JobRunKey(scope, job string) string { return scope + "\x00" + job }

// JobRuns returns every recorded job run, keyed by JobRunKey. The
// scheduler reads the whole (tiny) table once per pass rather than issuing
// a query per candidate job.
func (s *Store) JobRuns(ctx context.Context) (map[string]JobRun, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT scope, job, last_run, last_ok, last_error FROM job_runs")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]JobRun{}
	for rows.Next() {
		var r JobRun
		var lastRun, lastOK int64
		if err := rows.Scan(&r.Scope, &r.Job, &lastRun, &lastOK, &r.LastErr); err != nil {
			return nil, err
		}
		r.LastRun, r.LastOK = unixOrZero(lastRun), unixOrZero(lastOK)
		out[JobRunKey(r.Scope, r.Job)] = r
	}
	return out, rows.Err()
}

// RecordJobRun stores the outcome of one job attempt, replacing whatever
// was there. A failed run still updates last_run — the job is rescheduled
// normally rather than retried in a tight loop — while leaving last_ok at
// the last genuine success, so "when did this last actually work" survives
// a run of failures.
func (s *Store) RecordJobRun(ctx context.Context, r JobRun) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO job_runs(scope, job, last_run, last_ok, last_error)
		VALUES(?,?,?,?,?)
		ON CONFLICT(scope, job) DO UPDATE SET
		  last_run   = excluded.last_run,
		  last_ok    = MAX(excluded.last_ok, job_runs.last_ok),
		  last_error = excluded.last_error`,
		r.Scope, r.Job, unixOrZeroSecs(r.LastRun), unixOrZeroSecs(r.LastOK), r.LastErr)
	return err
}

// unixOrZero converts stored seconds to a time, mapping the 0 sentinel to
// the zero time rather than 1970 — the scheduler reads a zero time as
// "never run", which must not be confused with a real timestamp.
func unixOrZero(secs int64) time.Time {
	if secs <= 0 {
		return time.Time{}
	}
	return time.Unix(secs, 0)
}

// unixOrZeroSecs is the inverse, mapping the zero time back to 0.
func unixOrZeroSecs(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}
