package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Online artwork lookup results (TC-0228 Revision §5): the artwork_lookups
// and artwork_lookup_files tables (see their schema comment). The server's
// lookup runs write rows, the Album art page reads and decides them, and
// artwork_prune bounds them.

// Artwork lookup row states.
const (
	ArtworkStateReview  = "review"  // candidates found, nothing applied yet
	ArtworkStateApplied = "applied" // a candidate was written (Applied says which)
	ArtworkStateNothing = "nothing" // the catalogs had nothing for it
	ArtworkStateSkipped = "skipped" // a user said no
)

// ArtworkStates lists every state, as the API accepts them.
var ArtworkStates = []string{ArtworkStateReview, ArtworkStateApplied, ArtworkStateNothing, ArtworkStateSkipped}

// MaxArtworkLookupFiles is the safety cap on how many files the results
// cover (ten full 2,000-file runs); past it artwork_prune drops the oldest
// rows first.
const MaxArtworkLookupFiles = 20000

// An ArtworkLookup is one lookup group's row.
type ArtworkLookup struct {
	ID       int64
	Library  string
	GroupKey string
	// What was looked up, for display.
	Artist, Album, Title string
	State                string
	Tier                 string
	// Candidates is the JSON array of artlookup.Candidate, best first;
	// this package does not interpret it.
	Candidates string
	// Applied is the index of the candidate written, -1 when none.
	Applied    int
	Run        string
	LookedUpAt int64
	ExpiresAt  int64
	// Fill is what the lookup was asked to fill: nil when not recorded (a
	// one-file Search again, or a row from before it was kept), empty for
	// the picture only.
	Fill []string
	// Error is set on a row the catalogs could not answer (state nothing):
	// it is there to be seen and searched by hand, and does not count as
	// looked up.
	Error string
	// FileIDs are the files the row covers that are still indexed (on
	// write: the files it is to cover).
	FileIDs []string
}

func encodeRowFill(f []string) string {
	switch {
	case f == nil:
		return ""
	case len(f) == 0:
		return "none"
	}
	return strings.Join(f, ",")
}

func decodeRowFill(s string) []string {
	switch s {
	case "":
		return nil
	case "none":
		return []string{}
	}
	return strings.Split(s, ",")
}

// PutArtworkLookup stores a new row for l.FileIDs, taking each file out of
// whatever row held it before (a file is in at most one row) and deleting
// a row that is left with no files. It returns the new row's id.
func (s *Store) PutArtworkLookup(ctx context.Context, l ArtworkLookup) (int64, error) {
	if len(l.FileIDs) == 0 {
		return 0, errors.New("artwork lookup row with no files")
	}
	if l.Candidates == "" {
		l.Candidates = "[]"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	old, err := detachArtworkFiles(ctx, tx, l.FileIDs)
	if err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO artwork_lookups(library, group_key, artist, album, title, state, tier,
		  candidates, applied, run, looked_up_at, expires_at, fill, error)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		l.Library, l.GroupKey, l.Artist, l.Album, l.Title, l.State, l.Tier,
		l.Candidates, l.Applied, l.Run, l.LookedUpAt, l.ExpiresAt, encodeRowFill(l.Fill), l.Error)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for _, f := range l.FileIDs {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO artwork_lookup_files(file_id, lookup_id) VALUES(?, ?)", f, id); err != nil {
			return 0, err
		}
	}
	if err := dropEmptyArtworkLookups(ctx, tx, old); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// detachArtworkFiles removes the files' memberships, returning the rows
// they were in.
func detachArtworkFiles(ctx context.Context, tx *sql.Tx, files []string) ([]int64, error) {
	var old []int64
	for _, chunk := range chunks(files, 500) {
		args := anyArgs(chunk)
		rows, err := tx.QueryContext(ctx,
			"SELECT DISTINCT lookup_id FROM artwork_lookup_files WHERE file_id IN ("+placeholders(len(chunk))+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			old = append(old, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM artwork_lookup_files WHERE file_id IN ("+placeholders(len(chunk))+")", args...); err != nil {
			return nil, err
		}
	}
	return old, nil
}

func dropEmptyArtworkLookups(ctx context.Context, tx *sql.Tx, ids []int64) error {
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM artwork_lookups WHERE id = ?
			  AND NOT EXISTS (SELECT 1 FROM artwork_lookup_files WHERE lookup_id = ?)`, id, id); err != nil {
			return err
		}
	}
	return nil
}

// liveArtworkRow is the condition every read applies: not expired, and at
// least one of its files still indexed (a row whose files are all gone is
// hidden at once, before artwork_prune deletes it).
const liveArtworkRow = `l.expires_at > ? AND EXISTS (SELECT 1 FROM artwork_lookup_files af
	JOIN files f ON f.id = af.file_id WHERE af.lookup_id = l.id)`

const artworkLookupColumns = `l.id, l.library, l.group_key, l.artist, l.album, l.title, l.state, l.tier,
	l.candidates, l.applied, l.run, l.looked_up_at, l.expires_at, l.fill, l.error`

// ArtworkLookupFilter narrows ListArtworkLookups.
type ArtworkLookupFilter struct {
	State string  // "" = every state
	Run   string  // "" = every run
	IDs   []int64 // nil = every row
	// Libraries limits the rows to these libraries; nil means no limit (a
	// global admin), empty means none.
	Libraries []string
	Now       int64
	Limit     int
	Offset    int
}

func (f ArtworkLookupFilter) where() (string, []any) {
	clauses := []string{liveArtworkRow}
	args := []any{f.Now}
	if f.State != "" {
		clauses = append(clauses, "l.state = ?")
		args = append(args, f.State)
	}
	if f.Run != "" {
		clauses = append(clauses, "l.run = ?")
		args = append(args, f.Run)
	}
	if len(f.IDs) > 0 {
		clauses = append(clauses, "l.id IN ("+placeholders(len(f.IDs))+")")
		args = append(args, anyArgs(f.IDs)...)
	}
	if f.Libraries != nil {
		if len(f.Libraries) == 0 {
			clauses = append(clauses, "0")
		} else {
			clauses = append(clauses, "l.library IN ("+placeholders(len(f.Libraries))+")")
			args = append(args, anyArgs(f.Libraries)...)
		}
	}
	return strings.Join(clauses, " AND "), args
}

// ListArtworkLookups returns one page of live rows (with their files) and
// how many match in all. Rows to review come oldest first, the order they
// are decided in; every other state newest first.
func (s *Store) ListArtworkLookups(ctx context.Context, f ArtworkLookupFilter) ([]ArtworkLookup, int, error) {
	where, args := f.where()
	var total int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM artwork_lookups l WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	order := "l.looked_up_at DESC, l.id DESC"
	if f.State == ArtworkStateReview {
		order = "l.looked_up_at ASC, l.id ASC"
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	q := "SELECT " + artworkLookupColumns + " FROM artwork_lookups l WHERE " + where +
		" ORDER BY " + order + " LIMIT ? OFFSET ?"
	rows, err := s.queryArtworkLookups(ctx, q, append(args, limit, f.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// GetArtworkLookups returns the live rows among ids, with their files, in
// no particular order. A missing, expired or fileless id is left out.
func (s *Store) GetArtworkLookups(ctx context.Context, ids []int64, now int64) ([]ArtworkLookup, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := []any{now}
	for _, id := range ids {
		args = append(args, id)
	}
	return s.queryArtworkLookups(ctx, "SELECT "+artworkLookupColumns+" FROM artwork_lookups l WHERE "+
		liveArtworkRow+" AND l.id IN ("+placeholders(len(ids))+")", args...)
}

// ArtworkLookupForFile returns the live row that covers a file, or nil.
func (s *Store) ArtworkLookupForFile(ctx context.Context, fileID string, now int64) (*ArtworkLookup, error) {
	rows, err := s.queryArtworkLookups(ctx, "SELECT "+artworkLookupColumns+` FROM artwork_lookups l
		JOIN artwork_lookup_files m ON m.lookup_id = l.id WHERE m.file_id = ? AND `+liveArtworkRow, fileID, now)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

// ArtworkSeen is the live row that covers a file.
type ArtworkSeen struct {
	Row   int64
	State string
}

// ArtworkLookedUp reports which of the files are covered by a live row, and
// by which.
func (s *Store) ArtworkLookedUp(ctx context.Context, fileIDs []string, now int64) (map[string]ArtworkSeen, error) {
	out := map[string]ArtworkSeen{}
	for _, chunk := range chunks(fileIDs, 500) {
		args := append(anyArgs(chunk), now)
		rows, err := s.db.QueryContext(ctx, `SELECT m.file_id, l.id, l.state FROM artwork_lookup_files m
			JOIN artwork_lookups l ON l.id = m.lookup_id
			WHERE m.file_id IN (`+placeholders(len(chunk))+`) AND l.expires_at > ? AND l.error = ''`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var seen ArtworkSeen
			if err := rows.Scan(&id, &seen.Row, &seen.State); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = seen
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) queryArtworkLookups(ctx context.Context, q string, args ...any) ([]ArtworkLookup, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []ArtworkLookup
	byID := map[int64]int{}
	for rows.Next() {
		var l ArtworkLookup
		var fill string
		if err := rows.Scan(&l.ID, &l.Library, &l.GroupKey, &l.Artist, &l.Album, &l.Title, &l.State, &l.Tier,
			&l.Candidates, &l.Applied, &l.Run, &l.LookedUpAt, &l.ExpiresAt, &fill, &l.Error); err != nil {
			rows.Close()
			return nil, err
		}
		l.Fill = decodeRowFill(fill)
		l.FileIDs = []string{}
		byID[l.ID] = len(out)
		out = append(out, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	ids := make([]any, 0, len(out))
	for _, l := range out {
		ids = append(ids, l.ID)
	}
	frows, err := s.db.QueryContext(ctx, `SELECT m.lookup_id, m.file_id FROM artwork_lookup_files m
		JOIN files f ON f.id = m.file_id
		WHERE m.lookup_id IN (`+placeholders(len(ids))+`) ORDER BY f.path`, ids...)
	if err != nil {
		return nil, err
	}
	defer frows.Close()
	for frows.Next() {
		var lid int64
		var fid string
		if err := frows.Scan(&lid, &fid); err != nil {
			return nil, err
		}
		if i, ok := byID[lid]; ok {
			out[i].FileIDs = append(out[i].FileIDs, fid)
		}
	}
	return out, frows.Err()
}

// CountArtworkLookupsInReview counts the live rows waiting for a decision in
// the libraries (nil: every library). One indexed query, cheap enough for
// the dashboard's sidebar.
func (s *Store) CountArtworkLookupsInReview(ctx context.Context, libraries []string, now int64) (int, error) {
	where, args := ArtworkLookupFilter{State: ArtworkStateReview, Libraries: libraries, Now: now}.where()
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM artwork_lookups l WHERE "+where, args...).Scan(&n)
	return n, err
}

// SetArtworkLookupState records a decision on a row. applied is the index
// of the candidate written for ArtworkStateApplied, else -1.
func (s *Store) SetArtworkLookupState(ctx context.Context, id int64, state string, applied int) error {
	_, err := s.db.ExecContext(ctx, "UPDATE artwork_lookups SET state = ?, applied = ? WHERE id = ?", state, applied, id)
	return err
}

// ErrNoArtworkLookup reports a row that is not there.
var ErrNoArtworkLookup = errors.New("no such artwork lookup row")

// UpdateArtworkCandidates rewrites a row's candidates and state from what
// they are now, in one transaction, so two searches on a row cannot lose each
// other's additions.
func (s *Store) UpdateArtworkCandidates(ctx context.Context, id int64, update func(candidates, state string) (string, string)) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var candidates, state string
	err = tx.QueryRowContext(ctx, "SELECT candidates, state FROM artwork_lookups WHERE id = ?", id).Scan(&candidates, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoArtworkLookup
	}
	if err != nil {
		return err
	}
	candidates, state = update(candidates, state)
	// A row that gains a candidate is no longer a failed lookup.
	if _, err := tx.ExecContext(ctx, `UPDATE artwork_lookups SET candidates = ?, state = ?,
		error = CASE WHEN ? = 'nothing' THEN error ELSE '' END WHERE id = ?`,
		candidates, state, state, id); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteArtworkLookups removes rows (Clear), returning how many went.
func (s *Store) DeleteArtworkLookups(ctx context.Context, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var n int64
	for _, chunk := range chunks(ids, 500) {
		args := anyArgs(chunk)
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM artwork_lookup_files WHERE lookup_id IN ("+placeholders(len(chunk))+")", args...); err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx,
			"DELETE FROM artwork_lookups WHERE id IN ("+placeholders(len(chunk))+")", args...)
		if err != nil {
			return 0, err
		}
		k, _ := res.RowsAffected()
		n += k
	}
	return n, tx.Commit()
}

// RetimeArtworkLookups sets every row's expiry from its lookup time and the
// retention now in force, so changing "keep for N days" applies to the
// rows already there, not only to the next run's.
func (s *Store) RetimeArtworkLookups(ctx context.Context, keepDays int) error {
	_, err := s.db.ExecContext(ctx, "UPDATE artwork_lookups SET expires_at = looked_up_at + ?", int64(keepDays)*86400)
	return err
}

// PruneArtworkLookups deletes expired rows, memberships of files no longer
// indexed, rows left with no files, and, past maxFiles files in all, the
// oldest rows until the rest fit. It returns how many rows went.
func (s *Store) PruneArtworkLookups(ctx context.Context, now int64, maxFiles int) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var n int64
	exec := func(q string, args ...any) error {
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM artwork_lookups WHERE expires_at <= ?", now)
	if err != nil {
		return 0, err
	}
	k, _ := res.RowsAffected()
	n += k
	if err := exec("DELETE FROM artwork_lookup_files WHERE lookup_id NOT IN (SELECT id FROM artwork_lookups)"); err != nil {
		return 0, err
	}
	if err := exec("DELETE FROM artwork_lookup_files WHERE file_id NOT IN (SELECT id FROM files)"); err != nil {
		return 0, err
	}
	res, err = tx.ExecContext(ctx,
		"DELETE FROM artwork_lookups WHERE id NOT IN (SELECT DISTINCT lookup_id FROM artwork_lookup_files)")
	if err != nil {
		return 0, err
	}
	k, _ = res.RowsAffected()
	n += k

	var total int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM artwork_lookup_files").Scan(&total); err != nil {
		return 0, err
	}
	if total > maxFiles {
		rows, err := tx.QueryContext(ctx, `SELECT l.id, COUNT(m.file_id) FROM artwork_lookups l
			JOIN artwork_lookup_files m ON m.lookup_id = l.id
			GROUP BY l.id ORDER BY l.looked_up_at ASC, l.id ASC`)
		if err != nil {
			return 0, err
		}
		var drop []int64
		for rows.Next() && total > maxFiles {
			var id int64
			var c int
			if err := rows.Scan(&id, &c); err != nil {
				rows.Close()
				return 0, err
			}
			drop = append(drop, id)
			total -= c
		}
		rows.Close()
		for _, chunk := range chunks(drop, 500) {
			args := anyArgs(chunk)
			if err := exec("DELETE FROM artwork_lookup_files WHERE lookup_id IN ("+placeholders(len(chunk))+")", args...); err != nil {
				return 0, err
			}
			if err := exec("DELETE FROM artwork_lookups WHERE id IN ("+placeholders(len(chunk))+")", args...); err != nil {
				return 0, err
			}
		}
		n += int64(len(drop))
	}
	return n, tx.Commit()
}

func chunks[T any](s []T, n int) [][]T {
	var out [][]T
	for len(s) > n {
		out = append(out, s[:n])
		s = s[n:]
	}
	if len(s) > 0 {
		out = append(out, s)
	}
	return out
}

func anyArgs[T any](s []T) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}
