package db

import (
	"context"
	"time"
)

// DayFormat is how library_daily.day is written: a local calendar date.
//
// Local rather than UTC because the graph is read by the person whose evening
// it was. The cost is that a flush spanning midnight puts a few minutes on the
// wrong day, which is not worth solving for usage statistics but is worth
// knowing.
const DayFormat = "2006-01-02"

// Day renders a time as a library_daily key.
func Day(t time.Time) string { return t.Format(DayFormat) }

// DailyRow is one library's day, in two halves.
//
// The distinction is Prometheus': counters and gauges, kept apart because they
// aggregate differently and a client that treats one as the other draws a
// meaningless graph.
type DailyRow struct {
	Library string `json:"library"`
	Day     string `json:"day"`

	// Counters: the day's increase, not a running total. A flush adds to
	// these, and they start again at zero tomorrow — so summing a range of
	// days is meaningful, while expecting the series to be monotonic is not.
	BytesSent int64 `json:"bytes_sent"`
	// BytesRecv is what clients uploaded into the library that day, and it
	// is kept apart from BytesSent rather than netted against it: a server
	// whose job is to receive a camera roll and one nobody streams from look
	// identical if you only plot what was served.
	BytesRecv int64 `json:"bytes_recv"`
	Uploads   int64 `json:"uploads"`
	Writes    int64 `json:"writes"`
	Events    int64 `json:"events"`

	// Gauges: the last sample of that day. A flush replaces these. Averaging
	// or taking a max across days is meaningful; summing them is not, which is
	// the mistake this comment exists to prevent.
	Files      int64 `json:"files"`
	Bytes      int64 `json:"bytes"`
	TrashBytes int64 `json:"trash_bytes"`
}

// RecordDaily folds a flush into the day's rows.
//
// One statement expresses both semantics: counter columns add to what is
// there, gauge columns replace it. Writing it any other way — a read, then a
// computed write — would need a transaction to be correct and would still be
// slower.
func (s *Store) RecordDaily(ctx context.Context, rows []DailyRow) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO library_daily
			(library, day, bytes_sent, bytes_recv, uploads, writes, events, files, bytes, trash_bytes)
		VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(library, day) DO UPDATE SET
			bytes_sent  = library_daily.bytes_sent + excluded.bytes_sent,
			bytes_recv  = library_daily.bytes_recv + excluded.bytes_recv,
			uploads     = library_daily.uploads    + excluded.uploads,
			writes      = library_daily.writes     + excluded.writes,
			events      = library_daily.events     + excluded.events,
			files       = excluded.files,
			bytes       = excluded.bytes,
			trash_bytes = excluded.trash_bytes`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, r := range rows {
		if _, err := stmt.ExecContext(ctx, r.Library, r.Day,
			r.BytesSent, r.BytesRecv, r.Uploads, r.Writes, r.Events,
			r.Files, r.Bytes, r.TrashBytes); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DailyActivity returns a library's rows from since (inclusive), oldest first.
func (s *Store) DailyActivity(ctx context.Context, library, since string) ([]DailyRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT library, day, bytes_sent, bytes_recv, uploads, writes, events,
		       files, bytes, trash_bytes
		FROM library_daily WHERE library = ? AND day >= ? ORDER BY day`, library, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DailyRow{}
	for rows.Next() {
		var r DailyRow
		if err := rows.Scan(&r.Library, &r.Day, &r.BytesSent, &r.BytesRecv, &r.Uploads,
			&r.Writes, &r.Events, &r.Files, &r.Bytes, &r.TrashBytes); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClearDailyActivity removes a library's history, for a library that has
// switched usage statistics off or been deleted. "Off" has to mean "no
// history", the same as it does for diagnostics.
func (s *Store) ClearDailyActivity(ctx context.Context, library string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM library_daily WHERE library = ?", library)
	return err
}

// PruneDailyActivity drops rows older than the given day, across all
// libraries. Retention is global — per-library retention on a table of a few
// thousand rows buys nothing, and one number an owner can shorten is easier to
// reason about than a policy per library.
func (s *Store) PruneDailyActivity(ctx context.Context, before string) (int64, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM library_daily WHERE day < ?", before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
