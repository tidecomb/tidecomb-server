package db

import (
	"context"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/config"
)

// LibraryEvent is one recorded fact about a scan: usually a file whose
// metadata could not be read, and the tool's own explanation.
//
// This exists because a scan used to report "16 failed" and nothing else,
// which named no file and offered no reason — the user could see that
// something was wrong but not what, or where, or whether it mattered.
type LibraryEvent struct {
	ID      int64
	Library string
	TS      int64  // unix seconds
	Level   string // LevelWarn | LevelError
	Event   string // EventExtractFailed | EventScanDone | EventScanError
	FileID  string // "" for library-level events
	Path    string // library-relative
	Detail  string
}

// Event levels.
const (
	LevelInfo  = "info"
	LevelWarn  = "warn"
	LevelError = "error"
)

// Event kinds.
//
// Scheduled work has to be discoverable after the fact through the same
// machinery as everything else: work that happens invisibly on a timer is
// indistinguishable from a bug when it misbehaves.
const (
	EventExtractFailed = "extract_failed"
	EventScanDone      = "scan_done"
	EventScanError     = "scan_error"
	// EventMediaIncomplete is a file whose container declares more bytes
	// than the file holds — truncated media behind intact headers. It is
	// deliberately not an extract_failed: the file reads fine, indexes fine
	// and half-plays, which is exactly why nothing else notices it.
	EventMediaIncomplete = "media_incomplete"
	// EventBackfillFailed is a file the backfill_date_from_mtime setting
	// tried to give a date tag, whose write did not take effect — same
	// "reads fine otherwise" reasoning as EventMediaIncomplete, and the
	// same retract-on-reverify lifecycle: cleared only when a later pass
	// re-attempts that exact file and it either succeeds or is no longer a
	// candidate, since an ordinary scan only revisits pending files.
	EventBackfillFailed = "backfill_failed"
	// EventEditListReplays is a file whose edit list plays the same media
	// more than once (internal/editlist), so ffmpeg reads — and any encode
	// or remux writes — it longer than it is. Found by the same integrity
	// check as EventMediaIncomplete and retracted the same way (a later
	// check of that file coming back clean, e.g. after Repair file).
	EventEditListReplays = "edit_list_replays"
	// EventTrailingData is a file with stray bytes after complete media —
	// appended by some other tool; every sample is present. Found by the
	// integrity check, which used to misreport it as media_incomplete
	// (MissingBytes reads the stray bytes as a box header), and retracted
	// the same way.
	EventTrailingData = "trailing_data"
	// EventTempSwept is written by the scheduler, not a scan. Note there
	// is deliberately no event for log retention: that job trims this very
	// table, so a row reporting it would count against the cap it just
	// enforced and keep the table permanently one row over.
	EventTempSwept = "temp_swept" // orphaned remux temps removed
)

// DefaultEventRetention is how many events a library keeps when it has not
// configured its own cap. A scan of a badly broken library can produce one
// per file, and the value of an old event decays fast — the current state
// of the library is what matters, and a rescan regenerates it.
//
// The value lives in config beside the rest of the per-library defaults so
// the setting and its fallback cannot drift apart.
const DefaultEventRetention = config.DefaultLogMaxEntries

const libraryEventCols = "id, library, ts, level, event, file_id, path, detail"

func scanLibraryEvent(row interface{ Scan(...any) error }) (*LibraryEvent, error) {
	var e LibraryEvent
	if err := row.Scan(&e.ID, &e.Library, &e.TS, &e.Level, &e.Event,
		&e.FileID, &e.Path, &e.Detail); err != nil {
		return nil, err
	}
	return &e, nil
}

// maxEventDetail bounds a stored detail string. The tool wrappers already
// truncate their stderr, but nothing stops a future caller passing
// something enormous, and these rows are read back into a web page.
const maxEventDetail = 2000

// AppendEvents records events, in one transaction. Callers decide whether
// recording is wanted at all (see config.Library.RecordsDiagnostics); this
// writes whatever it is given.
func (s *Store) AppendEvents(ctx context.Context, events []LibraryEvent) error {
	if len(events) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx,
		"INSERT INTO library_events(library, ts, level, event, file_id, path, detail) VALUES(?,?,?,?,?,?,?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, e := range events {
		detail := e.Detail
		if len(detail) > maxEventDetail {
			detail = detail[:maxEventDetail] + "…"
		}
		if _, err := stmt.ExecContext(ctx, e.Library, e.TS, e.Level, e.Event,
			e.FileID, e.Path, detail); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// EventFilter narrows a listing. The zero value returns the most recent
// events of every level.
type EventFilter struct {
	Level  string // "" = any
	Event  string // "" = any
	Limit  int    // <= 0 = defaultEventLimit
	Before int64  // exclusive upper bound on id; 0 = from the newest
}

const defaultEventLimit = 100

// ListEvents returns a library's events, newest first.
//
// Pagination is keyset on the id rather than an OFFSET: ids are monotonic
// and a scan can be appending while the page is being read, which would
// make an offset skip or repeat rows.
func (s *Store) ListEvents(ctx context.Context, library string, f EventFilter) ([]LibraryEvent, error) {
	q := "SELECT " + libraryEventCols + " FROM library_events WHERE library = ?"
	args := []any{library}
	if f.Level != "" {
		q += " AND level = ?"
		args = append(args, f.Level)
	}
	if f.Event != "" {
		q += " AND event = ?"
		args = append(args, f.Event)
	}
	if f.Before > 0 {
		q += " AND id < ?"
		args = append(args, f.Before)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = defaultEventLimit
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LibraryEvent
	for rows.Next() {
		e, err := scanLibraryEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// CountEvents returns how many events a library has, by level. Levels with
// no events are absent from the map.
func (s *Store) CountEvents(ctx context.Context, library string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT level, COUNT(*) FROM library_events WHERE library = ? GROUP BY level", library)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var level string
		var n int
		if err := rows.Scan(&level, &n); err != nil {
			return nil, err
		}
		out[level] = n
	}
	return out, rows.Err()
}

// ClearEvents discards a library's whole event history.
func (s *Store) ClearEvents(ctx context.Context, library string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM library_events WHERE library = ?", library)
	return err
}

// PruneEvents keeps only a library's newest keep events. Called at the end
// of a scan, which is the only thing that grows the table.
func (s *Store) PruneEvents(ctx context.Context, library string, keep int) error {
	if keep <= 0 {
		return s.ClearEvents(ctx, library)
	}
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM library_events
		 WHERE library = ?
		   AND id NOT IN (
		       SELECT id FROM library_events WHERE library = ? ORDER BY id DESC LIMIT ?
		   )`, library, library, keep)
	return err
}

// ApplyEventRetention enforces a library's retention policy: at most
// maxEntries rows, none older than the olderThan unix timestamp. It
// returns how many rows it removed.
//
// Each cap is independent and each is switched off by a non-positive
// value, which is why this is a separate method rather than a wider
// PruneEvents: that one reads keep <= 0 as "clear everything", and
// overloading it would make "no count cap" mean "delete the lot".
func (s *Store) ApplyEventRetention(ctx context.Context, library string, maxEntries int, olderThan int64) (int64, error) {
	var removed int64
	if olderThan > 0 {
		res, err := s.db.ExecContext(ctx,
			"DELETE FROM library_events WHERE library = ? AND ts < ?", library, olderThan)
		if err != nil {
			return removed, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return removed, err
		}
		removed += n
	}
	if maxEntries > 0 {
		res, err := s.db.ExecContext(ctx, `
			DELETE FROM library_events
			 WHERE library = ?
			   AND id NOT IN (
			       SELECT id FROM library_events WHERE library = ? ORDER BY id DESC LIMIT ?
			   )`, library, library, maxEntries)
		if err != nil {
			return removed, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return removed, err
		}
		removed += n
	}
	return removed, nil
}

// ClearEventsFor discards a library's events of one kind, used when a scan
// starts so the listing reflects the current state of the library rather
// than accumulating a duplicate row per file per scan. Scan-level events
// (the run history) are left alone.
func (s *Store) ClearEventsFor(ctx context.Context, library, event string) error {
	_, err := s.db.ExecContext(ctx,
		"DELETE FROM library_events WHERE library = ? AND event = ?", library, event)
	return err
}

// EventFileIDs returns the file ids that currently carry an event of one
// kind in a library.
//
// It exists so a scan can *retract* a finding precisely. An event that
// describes a file's condition rather than an incident — media_incomplete —
// must disappear once the file is repaired, but only a scan that actually
// re-checked that file may say so, which rules out the blanket
// ClearEventsFor that extract_failed uses. Reading the small set of already
// flagged files up front means the common case (nothing flagged) costs one
// query and no deletes at all.
func (s *Store) EventFileIDs(ctx context.Context, library, event string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT DISTINCT file_id FROM library_events WHERE library = ? AND event = ? AND file_id <> ''",
		library, event)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// DeleteEventsForFiles removes one kind of event for specific files.
func (s *Store) DeleteEventsForFiles(ctx context.Context, library, event string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	q := "DELETE FROM library_events WHERE library = ? AND event = ? AND file_id IN (?" +
		strings.Repeat(",?", len(ids)-1) + ")"
	args := make([]any, 0, len(ids)+2)
	args = append(args, library, event)
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := s.db.ExecContext(ctx, q, args...)
	return err
}

// TrimDetail normalizes a tool's error text for storage: single-line and
// bounded. Exported because the server builds detail strings too.
func TrimDetail(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
