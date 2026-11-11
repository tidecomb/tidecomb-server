package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// Finished-job states, as stored in job_history.state. A live job is only
// ever "running"; these are the three ways one stops.
const (
	JobStateCompleted = "completed" // ran to the end; per-item failures are in Failed
	JobStateFailed    = "failed"    // stopped on an error that ended the whole job
	JobStateCancelled = "cancelled" // stopped because someone asked it to
)

// Job origins, as stored in job_history.origin.
const (
	JobOriginUser     = "user"     // started by a request (UserID may still be "")
	JobOriginSchedule = "schedule" // started by the maintenance scheduler
)

// A JobHistory is one finished job. See the job_history schema comment.
type JobHistory struct {
	ID         int64
	JobID      string // the live "<kind>:<scope>" id it ran under
	Kind       string
	Title      string
	State      string   // JobStateCompleted | JobStateFailed | JobStateCancelled
	Library    string   // set for a single-library job
	Libraries  []string // set for a batch pass spanning several
	UserID     string   // users.id, "" when no account started it
	Username   string   // as of the run
	Origin     string   // JobOriginUser | JobOriginSchedule
	StartedAt  int64    // unix seconds
	FinishedAt int64    // unix seconds
	Done       int64
	Total      int64
	Failed     int64
	Error      string
	Summary    string // per-kind JSON, "" when none
	// Log is the job's saved output, for AddJobHistory to write to
	// job_history_log. nil means the kind keeps none (every kind but
	// encode); a non-nil "" is a saved output that happened to be empty,
	// which an encode at ffmpeg's -v error usually is.
	Log *string
	// HasLog is set by ListJobHistory: whether a job_history_log row
	// exists. The text itself is only read one row at a time
	// (JobHistoryLog), never with the listing.
	HasLog bool
}

// AddJobHistory appends one finished job, returning its row id.
func (s *Store) AddJobHistory(ctx context.Context, h JobHistory) (int64, error) {
	libs := h.Libraries
	if libs == nil {
		libs = []string{}
	}
	libsJSON, err := json.Marshal(libs)
	if err != nil {
		return 0, err
	}
	origin := h.Origin
	if origin == "" {
		origin = JobOriginUser
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO job_history(job_id, kind, title, state, library, libraries,
		  user_id, username, origin, started_at, finished_at, done, total, failed,
		  error, summary)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		h.JobID, h.Kind, h.Title, h.State, h.Library, string(libsJSON),
		h.UserID, h.Username, origin, h.StartedAt, h.FinishedAt, h.Done, h.Total, h.Failed,
		h.Error, h.Summary)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if h.Log != nil {
		// OR REPLACE: a history id is never reused while its log row
		// exists (every delete path sweeps orphans), but a stale row left
		// by an interrupted sweep must not fail the insert that follows.
		if _, err := tx.ExecContext(ctx,
			"INSERT OR REPLACE INTO job_history_log(history_id, log) VALUES(?, ?)", id, *h.Log); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// ListJobHistory returns finished jobs that finished at or after since
// (unix seconds), newest first, at most limit of them (limit <= 0 means no
// limit). The since bound is what makes the retention window exact on read
// even though history_prune only trims the table once a day.
func (s *Store) ListJobHistory(ctx context.Context, since int64, limit int) ([]JobHistory, error) {
	q := jobHistorySelect + ` WHERE finished_at >= ?
		ORDER BY finished_at DESC, id DESC`
	args := []any{since}
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	return s.queryJobHistory(ctx, q, args...)
}

// GetJobHistory returns one row by id, with ok false when there is none.
// It applies no retention bound; a caller that must match what the list
// shows checks FinishedAt itself.
func (s *Store) GetJobHistory(ctx context.Context, id int64) (JobHistory, bool, error) {
	rows, err := s.queryJobHistory(ctx, jobHistorySelect+" WHERE id = ?", id)
	if err != nil || len(rows) == 0 {
		return JobHistory{}, false, err
	}
	return rows[0], true, nil
}

// jobHistorySelect is every job_history column plus HasLog, for
// queryJobHistory's Scan order.
const jobHistorySelect = `SELECT id, job_id, kind, title, state, library, libraries, user_id,
	  username, origin, started_at, finished_at, done, total, failed, error, summary,
	  EXISTS (SELECT 1 FROM job_history_log l WHERE l.history_id = job_history.id)
	FROM job_history`

func (s *Store) queryJobHistory(ctx context.Context, q string, args ...any) ([]JobHistory, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobHistory
	for rows.Next() {
		var h JobHistory
		var libsJSON string
		if err := rows.Scan(&h.ID, &h.JobID, &h.Kind, &h.Title, &h.State, &h.Library,
			&libsJSON, &h.UserID, &h.Username, &h.Origin, &h.StartedAt, &h.FinishedAt,
			&h.Done, &h.Total, &h.Failed, &h.Error, &h.Summary, &h.HasLog); err != nil {
			return nil, err
		}
		// A malformed array reads as "no libraries" rather than failing the
		// whole listing; the caller's visibility check then treats the row as
		// library-less, which for anything but an install means admin-only
		// management — the conservative direction.
		_ = json.Unmarshal([]byte(libsJSON), &h.Libraries)
		if len(h.Libraries) == 0 {
			h.Libraries = nil
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// DeleteJobHistory removes the given rows, returning how many went.
func (s *Store) DeleteJobHistory(ctx context.Context, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	// Chunked, so a Clear over a long retention window stays under
	// SQLite's bound-parameter limit.
	const chunk = 500
	var total int64
	for len(ids) > 0 {
		n := min(len(ids), chunk)
		args := make([]any, n)
		for i, id := range ids[:n] {
			args[i] = id
		}
		res, err := s.db.ExecContext(ctx,
			"DELETE FROM job_history WHERE id IN (?"+strings.Repeat(",?", n-1)+")", args...)
		if err != nil {
			return total, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += affected
		ids = ids[n:]
	}
	return total, deleteOrphanJobLogs(ctx, s.db)
}

// PruneJobHistory removes every row that finished before cutoff (unix
// seconds), returning how many went. A cutoff in the future clears the
// table — how turning history off purges what was kept.
func (s *Store) PruneJobHistory(ctx context.Context, cutoff int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM job_history WHERE finished_at < ?", cutoff)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return n, err
	}
	return n, deleteOrphanJobLogs(ctx, s.db)
}

// ErrNoJobLog is JobHistoryLog's answer for a row that kept no output, or
// no longer exists.
var ErrNoJobLog = errors.New("no saved output for this job")

// JobHistoryLog returns one finished job's saved output.
func (s *Store) JobHistoryLog(ctx context.Context, historyID int64) (string, error) {
	var log string
	err := s.db.QueryRowContext(ctx,
		"SELECT log FROM job_history_log WHERE history_id = ?", historyID).Scan(&log)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNoJobLog
	}
	return log, err
}

// execer is what deleteOrphanJobLogs needs, so DeleteLibrary can run it
// inside its own transaction and the other delete paths on the store.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// deleteOrphanJobLogs drops every saved output whose job_history row is
// gone. The one removal rule for job_history_log: rather than an eighth
// hand-kept purge list, every path that deletes job_history rows — the
// retention prune and the settings PATCH (both PruneJobHistory), Clear
// (DeleteJobHistory) and DeleteLibrary — calls this afterwards, so the log
// always follows its row out whatever decided the row should go.
func deleteOrphanJobLogs(ctx context.Context, e execer) error {
	_, err := e.ExecContext(ctx,
		"DELETE FROM job_history_log WHERE history_id NOT IN (SELECT id FROM job_history)")
	return err
}
