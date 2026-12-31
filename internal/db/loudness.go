package db

import (
	"context"
	"encoding/json"
)

// Loudness statuses. Every status means "done": a file is measured again only
// when its record is cleared.
const (
	LoudnessMeasured   = "measured"
	LoudnessSilent     = "silent"     // nothing loud enough, or long enough, to measure
	LoudnessUnreadable = "unreadable" // no audio stream that decodes
)

// Loudness is an audio file's measured loudness (TC-0266). The numbers are set
// only when Status is LoudnessMeasured. What a client does with them is its own
// business: the server stores no boost.
//
// It is kept through a tag edit and a move, and cleared when the audio may have
// changed: see scan.RefreshReplacedFile and the scan's own writeUpdates.
type Loudness struct {
	Status         string   `json:"status" yaml:"status"`
	IntegratedLUFS *float64 `json:"integrated_lufs,omitempty" yaml:"integrated_lufs,omitempty"`
	TruePeakDBTP   *float64 `json:"true_peak_dbtp,omitempty" yaml:"true_peak_dbtp,omitempty"`
}

// loudnessPendingWhere selects a library's audio files with no loudness record.
const loudnessPendingWhere = ` FROM files WHERE library = ? AND type = 'audio' AND json_extract(doc,'$.loudness') IS NULL`

// CountLoudnessPending is how many files LoudnessPending would return.
func (s *Store) CountLoudnessPending(ctx context.Context, library string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT count(*)"+loudnessPendingWhere, library).Scan(&n)
	return n, err
}

// LoudnessPending lists a library's audio files that have not been measured.
func (s *Store) LoudnessPending(ctx context.Context, library string) ([]FileRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, doc->>'path', doc->>'mtime', doc->>'size'`+loudnessPendingWhere+` ORDER BY path`, library)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileRow
	for rows.Next() {
		r := FileRow{Library: library}
		if err := rows.Scan(&r.ID, &r.Path, &r.Mtime, &r.Size); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetLoudness records a measurement of the file as f describes it, reporting
// whether it was stored. It is not when the record's stat has moved since f was
// read: the measurement took long enough for a cut or an edit to replace the
// file under it, and a number for the old audio must not land on the new.
func (s *Store) SetLoudness(ctx context.Context, f FileRow, l Loudness) (bool, error) {
	buf, err := json.Marshal(l)
	if err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE files SET doc = json_set(doc, '$.loudness', json(?))
		 WHERE id = ? AND doc->>'mtime' = ? AND doc->>'size' = ?`, string(buf), f.ID, f.Mtime, f.Size)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
