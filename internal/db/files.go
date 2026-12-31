package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// FileRow is a lightweight identity/stat projection used by the scanner
// and bulk operations (avoids decoding the whole document).
type FileRow struct {
	ID      string
	Library string
	Path    string
	Mtime   int64
	Size    int64
	Type    string // the file's own media kind; set by ResolveFiles
	Csig    string // stored content signature; set by PendingFiles and SignedFiles
}

// SearchFiles returns the documents matching the pure WHERE clause
// (from search.BuildWhere), with paging. where may be "" (match all);
// args fill its placeholders. order is an ORDER BY clause built by
// search.OrderBy from its allow-list — never user input — and defaults
// to library then path when empty.
func (s *Store) SearchFiles(ctx context.Context, where string, args []any, order string, limit, offset int) ([]File, error) {
	q := "SELECT doc FROM files"
	if where != "" {
		q += " WHERE " + where
	}
	if order == "" {
		order = "library, path"
	}
	q += " ORDER BY " + order
	return s.runFilesQuery(ctx, q, args, limit, offset)
}

// SearchFilesRanked is SearchFiles's relevance-ordered counterpart, used
// only for a full-text query ranked by FTS5 bm25() — see
// search.resolveRelevance, which decides when that applies, and Run,
// which calls this instead of SearchFiles+OrderBy in that case.
//
// It joins files to a derived subquery over files_fts exposing only an
// aliased rowid and bm25 score (fts_rowid, rank) — not files_fts's raw
// columns — and orders by that score. A direct join to files_fts itself
// would be the more obvious "ORDER BY rank" shape, but files_fts and
// files share several column names (title, artist, album, ... — compare
// ftsSchemaSQL and filesTableSQL in schema.go), which would make every
// unqualified column reference BuildWhere emits (genre = ?, path LIKE
// ..., etc.) ambiguous the moment both tables are in scope together. The
// derived subquery sidesteps that: it exposes nothing that collides.
//
// where/args are exactly what search.BuildWhere already produces,
// including its own "rowid IN (SELECT rowid FROM files_fts WHERE
// files_fts MATCH ?)" filter — redundant alongside the JOIN's narrower
// row set, but harmless (it's the same match, index-backed) and cheaper
// to leave in than to special-case out.
//
// match is the FTS5 MATCH expression to score against (search.toFTSMatch's
// output, already '-escaped by resolveRelevance) and weights the bm25()
// per-column weight list (search.relevanceWeights) — both inlined as SQL
// literals rather than bound, since both are Go-constructed strings with
// no path from user input to a quote/semicolon/backslash, not raw
// request text. desc reverses the ranking (least-relevant-first); bm25()
// returns values <= 0, more negative meaning a better match, so plain
// ascending order already puts the best match first.
//
// An earlier version of this scored relevance with a correlated scalar
// subquery inside a plain ORDER BY (no JOIN needed, so it lived directly
// in search.OrderBy) — but at 100k rows it took over a minute per page in
// testing, roughly 1000x slower than this JOIN shape, so it was not
// shipped. Kept in mind as the reason this exists as a separate method
// instead of a parameter on SearchFiles: the two have incompatible FROM
// clauses, not just different ORDER BY text.
func (s *Store) SearchFilesRanked(ctx context.Context, where string, args []any, match, weights string, desc bool, limit, offset int) ([]File, error) {
	q := "SELECT files.doc FROM files JOIN " +
		"(SELECT rowid AS fts_rowid, bm25(files_fts, " + weights + ") AS rank " +
		"FROM files_fts WHERE files_fts MATCH '" + match + "') AS fts_rank " +
		"ON fts_rank.fts_rowid = files.rowid"
	if where != "" {
		q += " WHERE " + where
	}
	dir := ""
	if desc {
		dir = " DESC"
	}
	q += " ORDER BY fts_rank.rank" + dir + ", library, path"
	return s.runFilesQuery(ctx, q, args, limit, offset)
}

// runFilesQuery appends paging to a "SELECT ... FROM files ... ORDER BY
// ..." query (the caller builds everything through ORDER BY) and decodes
// the returned documents. Shared by SearchFiles and SearchFilesRanked,
// which differ only in how they build the FROM/WHERE/ORDER BY text above.
func (s *Store) runFilesQuery(ctx context.Context, q string, args []any, limit, offset int) ([]File, error) {
	switch {
	case limit > 0:
		q += " LIMIT ?"
		args = append(args, limit)
		if offset > 0 {
			q += " OFFSET ?"
			args = append(args, offset)
		}
	case offset > 0:
		q += " LIMIT -1 OFFSET ?"
		args = append(args, offset)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []File
	for rows.Next() {
		var doc string
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		var f File
		if err := json.Unmarshal([]byte(doc), &f); err != nil {
			return nil, fmt.Errorf("decoding file document: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// CountFiles returns how many files match the WHERE clause.
func (s *Store) CountFiles(ctx context.Context, where string, args []any) (int64, error) {
	q := "SELECT count(*) FROM files"
	if where != "" {
		q += " WHERE " + where
	}
	var n int64
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&n)
	return n, err
}

// SumFilesSize returns how many files match the WHERE clause and their
// total byte size — the dynamic-collection counterpart to
// CountCollectionItems, which answers the same question for a curated
// member list.
//
// Size lives in the JSON document, not a column, so the SUM extracts it
// from every matching row. That is why this is not folded into
// CountFiles: a caller that only needs the count must not pay for it.
// See collInfo, which asks for the size only on the single-collection
// path and never while rendering a list of them.
func (s *Store) SumFilesSize(ctx context.Context, where string, args []any) (int64, int64, error) {
	q := "SELECT count(*), COALESCE(SUM(doc->>'size'), 0) FROM files"
	if where != "" {
		q += " WHERE " + where
	}
	var n, total int64
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&n, &total)
	return n, total, err
}

// CountFilesByKind returns how many files match the WHERE clause, both
// in total and broken down by the file's own media kind. Kinds with no
// matches are absent, so a caller can test presence rather than compare
// to zero (the same contract as BatchSummaryRow.Kinds). It answers the
// same question as CountFiles in one query, so callers use one or the
// other, never both.
//
// `type` is an unindexed VIRTUAL column — grouping on it extracts the
// key from every matching document — so callers ask for this only when
// they need the breakdown, not on every search.
func (s *Store) CountFilesByKind(ctx context.Context, where string, args []any) (map[string]int64, int64, error) {
	q := "SELECT type, count(*) FROM files"
	if where != "" {
		q += " WHERE " + where
	}
	q += " GROUP BY type"
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := map[string]int64{}
	var total int64
	for rows.Next() {
		var kind sql.NullString
		var n int64
		if err := rows.Scan(&kind, &n); err != nil {
			return nil, 0, err
		}
		total += n
		// Records written before per-file kinds have no type. They
		// count toward the total but belong to no kind, so the map
		// stays a truthful answer to "is there any audio here?".
		if kind.Valid && kind.String != "" {
			out[kind.String] = n
		}
	}
	return out, total, rows.Err()
}

// DuplicateMember is one file that shares its content signature (csig)
// with at least one other file — a member of a duplicate group. Csig is
// carried alongside the decoded document because it is not a field on
// File (it rides only inside the JSON doc), yet duplicate grouping keys
// on it.
type DuplicateMember struct {
	Csig string
	File File
}

// DuplicateFiles returns the files whose content signature (csig) is
// shared by more than one file of the given media kind, across the given
// libraries — i.e. the members of every duplicate group. Rows are
// ordered by csig (then library, path) so a caller can fold consecutive
// equal-csig rows into groups in a single pass.
//
// libraries == nil means no restriction (a global admin). A non-nil
// slice scopes to those library ids; an empty non-nil slice therefore
// matches nothing (a non-admin with no readable libraries), which is the
// safe reading — the caller must pass nil, never an empty slice, to mean
// "all".
//
// csig folds in file size and samples the file's head+tail (see
// internal/scan/csig.go), so an equal csig means identical bytes for the
// sampled regions and the exact size — exact-duplicate detection with
// zero file reads. csig is a generated column with a partial index
// (lateDerivedIndexSQL), so the grouping is index-backed; it was a
// full-table json_extract scan until the upload dedupe probe made that
// cost worth paying.
func (s *Store) DuplicateFiles(ctx context.Context, kind string, libraries []string) ([]DuplicateMember, error) {
	if libraries != nil && len(libraries) == 0 {
		return nil, nil // scoped to no libraries → nothing
	}
	scope := ""
	var scopeArgs []any
	if libraries != nil {
		scope = " AND library IN (" + strings.TrimSuffix(strings.Repeat("?,", len(libraries)), ",") + ")"
		for _, l := range libraries {
			scopeArgs = append(scopeArgs, l)
		}
	}
	// The csig subquery and the outer member select both filter by kind
	// and scope, so their args are supplied twice in order.
	args := []any{kind}
	args = append(args, scopeArgs...)
	args = append(args, kind)
	args = append(args, scopeArgs...)

	// Empty files are excluded: every zero-byte file has the same csig
	// (nothing to hash but the size 0), so they would collapse into one
	// giant bogus "duplicate" group. They are not the redundant copies this
	// tool is for.
	q := `SELECT csig, doc FROM files
WHERE type = ? AND size > 0 AND csig IS NOT NULL AND csig <> ''` + scope + `
  AND csig IN (
    SELECT csig FROM files
    WHERE type = ? AND size > 0 AND csig IS NOT NULL AND csig <> ''` + scope + `
    GROUP BY csig HAVING count(*) > 1
  )
ORDER BY csig, library, path`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DuplicateMember
	for rows.Next() {
		var csig, doc string
		if err := rows.Scan(&csig, &doc); err != nil {
			return nil, err
		}
		var f File
		if err := json.Unmarshal([]byte(doc), &f); err != nil {
			return nil, fmt.Errorf("decoding file document: %w", err)
		}
		out = append(out, DuplicateMember{Csig: csig, File: f})
	}
	return out, rows.Err()
}

// GetFileDoc returns the raw stored JSON document for one file, or
// sql.ErrNoRows if absent. The document is returned verbatim so every
// persisted field is surfaced (schemaless — new scan fields appear
// without a code change).
func (s *Store) GetFileDoc(ctx context.Context, id string) (json.RawMessage, error) {
	var doc string
	err := s.db.QueryRowContext(ctx, "SELECT doc FROM files WHERE id = ?", id).Scan(&doc)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(doc), nil
}

// FileIdentity returns one file's relative path, mtime and size.
func (s *Store) FileIdentity(ctx context.Context, id string) (rel string, mtime, size int64, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT doc->>'path', doc->>'mtime', doc->>'size' FROM files WHERE id = ?`, id).
		Scan(&rel, &mtime, &size)
	return
}

// StoredCsig returns one file's stored content signature, "" when it has none.
func (s *Store) StoredCsig(ctx context.Context, id string) (string, error) {
	var sig string
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(doc->>'csig','') FROM files WHERE id = ?`, id).Scan(&sig)
	return sig, err
}

// FileIDByPath returns the record id at a library-relative path, and
// whether one exists. It is the inverse of FileIdentity.
//
// Container conversion needs it: the file it is about to rewrite may or may
// not already be indexed, and the two cases must be handled differently. An
// indexed file has to keep its id through the rename (via MoveFile), because
// ratings, hand-entered metadata and collection membership all hang off it
// and a purge-plus-re-add would silently drop the file out of every
// collection. A file that was never indexed has nothing to preserve and is
// left for the scan to pick up as new.
func (s *Store) FileIDByPath(ctx context.Context, library, path string) (string, bool, error) {
	var id string
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM files WHERE library = ? AND path = ?`, library, path).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

// ExistingStats returns the current size/mtime for the given paths in a
// library, keyed by path (for scan's added/updated/unchanged classify).
func (s *Store) ExistingStats(ctx context.Context, library string, paths []string) (map[string]FileStat, error) {
	if len(paths) == 0 {
		return map[string]FileStat{}, nil
	}
	q := `SELECT doc->>'path', doc->>'size', doc->>'mtime' FROM files WHERE library = ? AND path IN (` +
		placeholders(len(paths)) + `)`
	args := make([]any, 0, len(paths)+1)
	args = append(args, library)
	for _, p := range paths {
		args = append(args, p)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]FileStat, len(paths))
	for rows.Next() {
		var st FileStat
		if err := rows.Scan(&st.Path, &st.Size, &st.Mtime); err != nil {
			return nil, err
		}
		out[st.Path] = st
	}
	return out, rows.Err()
}

// FileStat is one file's identity/stat used by scan classification.
// Type is the file's own media kind ("video"/"photo"/"audio"), set by the
// scanner from the file's extension; it is left empty by ExistingStats,
// which only classifies added/updated/unchanged and never writes.
type FileStat struct {
	Path  string
	Size  int64
	Mtime int64
	Type  string
}

// UpsertFiles writes the phase-1 identity/stat for a batch of walked
// files: a fresh row (new id) for new (library,path) pairs, or a stat
// refresh that preserves the existing id and all metadata for known
// ones. Each file carries its own kind (FileStat.Type) — a library may
// hold more than one. Runs in one transaction.
func (s *Store) UpsertFiles(ctx context.Context, library string, generation int64, files []FileStat) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// On conflict, patch only the stat fields so id/path/metadata are
	// untouched; excluded.doc is the row we tried to insert.
	const stmt = `INSERT INTO files(id, doc) VALUES(?, ?)
		ON CONFLICT(library, path) DO UPDATE SET doc = json_patch(doc, json_object(
			'type',      json_extract(excluded.doc,'$.type'),
			'size',      json_extract(excluded.doc,'$.size'),
			'mtime',     json_extract(excluded.doc,'$.mtime'),
			'last_seen', json_extract(excluded.doc,'$.last_seen')))`
	ps, err := tx.PrepareContext(ctx, stmt)
	if err != nil {
		return err
	}
	defer ps.Close()
	for _, f := range files {
		doc, err := json.Marshal(File{
			ID: NewID(), Library: library, Path: f.Path, Type: f.Type,
			Size: f.Size, Mtime: f.Mtime, LastSeen: generation,
		})
		if err != nil {
			return err
		}
		if _, err := ps.ExecContext(ctx, jsonExtractID(doc), string(doc)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PutFile inserts or replaces a complete file document in one call
// (assigning a fresh id when unset). Handy for seeding and for callers
// that already hold a fully-formed record.
func (s *Store) PutFile(ctx context.Context, f File) error {
	if f.ID == "" {
		f.ID = NewID()
	}
	doc, err := json.Marshal(f)
	if err != nil {
		return err
	}
	// On conflict the existing row wins the id. The id column is the
	// primary key and cannot change, while doc.id is a copy of it — so
	// taking excluded.doc wholesale leaves the two disagreeing, and every
	// collection membership, event row and thumbnail cache key is keyed on
	// the column. Rewriting doc.id from files.id keeps them one value.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO files(id, doc) VALUES(?, ?)
		 ON CONFLICT(library, path) DO UPDATE SET doc = json_set(excluded.doc, '$.id', files.id)`,
		f.ID, string(doc)); err != nil {
		return err
	}
	if err := recountLibrary(ctx, tx, f.Library); err != nil {
		return err
	}
	return tx.Commit()
}

// recountLibrary rewrites a library's file_count and total_size from the
// index, inside the caller's transaction. Every path that adds, removes or
// moves an indexed file outside a scan calls it, so the numbers
// GET /api/libraries reports move with the change instead of waiting for the
// next scan.
//
// It recomputes rather than incrementing: it cannot drift (a duplicate
// commit, a replaced row, a path collision all come out right by
// construction) and idx_files_lib_size covers it. last_scan is deliberately
// not touched: it stays the time of the last scan, which is what it says.
// The scan's own UpdateLibraryStats write remains the authority; the scan
// holds the ingest gate against upload commits for its walk, so the two
// cannot interleave on one library.
func recountLibrary(ctx context.Context, e execer, library string) error {
	if library == "" {
		return nil
	}
	_, err := e.ExecContext(ctx, `
		UPDATE libraries SET
		  file_count = (SELECT count(*) FROM files WHERE library = ?1),
		  total_size = (SELECT COALESCE(SUM(size), 0) FROM files WHERE library = ?1)
		WHERE id = ?1`, library)
	return err
}

// StaleFile is a purge-candidate row (last seen before the current scan)
// with the content signature and size a move match needs.
type StaleFile struct {
	ID   string
	Path string
	Csig string
	Size int64
}

// SignedFiles returns every file in a library with its stored content
// signature, for the --verify content check. Rows that have never had a
// signature computed come back with Csig == ""; the caller treats those as
// needing extraction, since they need a signature for move detection
// regardless.
func (s *Store) SignedFiles(ctx context.Context, library string) ([]FileRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, doc->>'path', doc->>'mtime', doc->>'size', COALESCE(doc->>'csig','')
		 FROM files WHERE library = ?`, library)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileRow
	for rows.Next() {
		var f FileRow
		f.Library = library
		if err := rows.Scan(&f.ID, &f.Path, &f.Mtime, &f.Size, &f.Csig); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Move records that the file with content signature matching an added
// path is the StaleID row relocated to NewPath (with refreshed stat).
type Move struct {
	StaleID string
	NewPath string
	Size    int64
	Mtime   int64
}

// StaleFiles returns the rows in a library not seen by the current scan
// (last_seen < generation) — the purge candidates — so the scanner can
// try to match them against newly-added files before purging. Rows
// without a stored content signature are still returned (Csig == "") but
// cannot be matched.
func (s *Store) StaleFiles(ctx context.Context, library string, generation int64) ([]StaleFile, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, doc->>'path', COALESCE(doc->>'csig',''), doc->>'size'
		 FROM files WHERE library = ? AND last_seen < ?`, library, generation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StaleFile
	for rows.Next() {
		var f StaleFile
		if err := rows.Scan(&f.ID, &f.Path, &f.Csig, &f.Size); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ApplyMoves reconciles detected moves in one transaction: for each move
// it deletes the freshly-inserted row occupying the new path, then
// rewrites the stale row onto that path with refreshed stat and a bumped
// last_seen (so the following purge spares it). The stale row keeps its
// id and all metadata; the extraction witness is cleared so the metadata
// phase re-extracts it at the new location (path-derived fields update).
func (s *Store) ApplyMoves(ctx context.Context, library string, generation int64, moves []Move) error {
	if len(moves) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Delete first to free UNIQUE(library, path) before the rewrite.
	del, err := tx.PrepareContext(ctx, `DELETE FROM files WHERE library = ? AND path = ?`)
	if err != nil {
		return err
	}
	defer del.Close()
	upd, err := tx.PrepareContext(ctx, `UPDATE files SET doc = json_patch(doc, json_object(
		'path', ?, 'size', ?, 'mtime', ?, 'last_seen', ?,
		'meta_mtime', null, 'meta_size', null)) WHERE id = ?`)
	if err != nil {
		return err
	}
	defer upd.Close()
	for _, m := range moves {
		if _, err := del.ExecContext(ctx, library, m.NewPath); err != nil {
			return err
		}
		if _, err := upd.ExecContext(ctx, m.NewPath, m.Size, m.Mtime, generation, m.StaleID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MoveFile relocates one file within its library to newPath for an
// in-app organize/move (the caller skips real on-disk collisions). It is the
// intra-library case of MoveFileTo — see that method for the full contract.
func (s *Store) MoveFile(ctx context.Context, library, id, newPath string, size, mtime int64) error {
	return s.MoveFileTo(ctx, library, id, newPath, size, mtime)
}

// MoveFileTo is MoveFile generalized to a possibly-different destination
// library, for a chosen-destination move that may relocate a file across
// libraries. It frees any stale row already occupying UNIQUE(toLibrary,
// newPath), then patches the file's stored **library alongside its path** in
// the same json_patch — both are VIRTUAL generated columns over the doc, so
// no DDL is needed. As with MoveFile it refreshes the stat, preserves the id
// and all metadata, clears the extraction witness so a later scan re-derives
// path-derived fields, and leaves last_seen untouched (this is a deliberate
// user action, not a scan reconciliation). The generated columns and FTS
// index follow the doc update automatically.
func (s *Store) MoveFileTo(ctx context.Context, toLibrary, id, newPath string, size, mtime int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var fromLib string
	if err := tx.QueryRowContext(ctx, `SELECT library FROM files WHERE id = ?`, id).Scan(&fromLib); err != nil &&
		!errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Free UNIQUE(library, path) if a stale record lingers at newPath in the
	// destination library; never delete the row we are about to move.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM files WHERE library = ? AND path = ? AND id <> ?`,
		toLibrary, newPath, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE files SET doc = json_patch(doc, json_object(
			'library', ?, 'path', ?, 'size', ?, 'mtime', ?,
			'meta_mtime', null, 'meta_size', null)) WHERE id = ?`,
		toLibrary, newPath, size, mtime, id); err != nil {
		return err
	}
	// A cross-library move changes both libraries' numbers; an in-library
	// one still changes the bytes when the stat's size differs.
	if err := recountLibrary(ctx, tx, toLibrary); err != nil {
		return err
	}
	if fromLib != toLibrary {
		if err := recountLibrary(ctx, tx, fromLib); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PurgeStale deletes files in a library not seen by the current scan
// (last_seen older than generation) and returns how many were removed.
//
// The library's per-file diagnostics for ids no longer in the index go in
// the same transaction. library_events has no foreign key (deliberately), so
// without this a vanished file's finding — a media_incomplete, say — stayed
// on the library page forever, naming a file nothing could open. The sweep
// is keyed on "not indexed anywhere" rather than on the rows just purged, so
// it also clears orphans left before this existed, and keeps the findings of
// a file that moved to another library under the same id.
func (s *Store) PurgeStale(ctx context.Context, library string, generation int64) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx,
		"DELETE FROM files WHERE library = ? AND last_seen < ?", library, generation)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM library_events WHERE library = ? AND file_id IS NOT NULL AND file_id <> ''
		 AND file_id NOT IN (SELECT id FROM files)`, library); err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}

// DeleteFile removes one file's index row and every control-plane trace of
// it, reporting whether a row actually went away.
//
// This is the deliberate-user-action counterpart to PurgeStale, and it
// differs in one way that matters: it purges collection membership. A scan
// purge is reconciliation and must not silently edit a curated collection,
// but a delete is the user saying so.
//
// One transaction, because neither collection_items nor library_events has
// a foreign key (deliberately — see the schema comments). A half-applied
// delete would leave rows referencing an id nothing can resolve and nothing
// ever cleans up. files_fts and file_keywords follow the row delete through
// their AFTER DELETE triggers.
func (s *Store) DeleteFile(ctx context.Context, library, id string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	// Bump the affected collections before their membership rows vanish —
	// clients cache on updated_at, and RemoveCollectionItem does the same.
	if _, err := tx.ExecContext(ctx,
		`UPDATE collections SET updated_at = ?
		  WHERE id IN (SELECT collection_id FROM collection_items WHERE file_id = ?)`,
		time.Now().Unix(), id); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM collection_items WHERE file_id = ?", id); err != nil {
		return false, err
	}
	// A scan only replaces the per-file diagnostics of files it walks, and
	// it will never walk this one again, so the row would otherwise be
	// immortal behind a link that 404s.
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM library_events WHERE file_id = ?", id); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx,
		"DELETE FROM files WHERE id = ? AND library = ?", id, library)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		if err := recountLibrary(ctx, tx, library); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// PendingFiles lists files in a library needing metadata extraction: the
// stat witness recorded at the last extraction (meta_mtime, meta_size) is
// missing or has drifted from the file's current mtime/size. force selects
// every row instead (tidecomb scan --refresh-all).
//
// Checking size as well as mtime is what catches an external tool that
// writes tags with the modification time preserved (exiftool -P, rsync
// --times, cp -p, a restored archive) — the byte count almost always moves
// even when mtime does not. An edit that preserves *both* is only
// detectable by content, which is what `tidecomb scan --verify` is for.
func (s *Store) PendingFiles(ctx context.Context, library string, force bool) ([]FileRow, error) {
	q := `SELECT id, doc->>'path', doc->>'mtime', doc->>'size', COALESCE(doc->>'csig','') FROM files WHERE library = ?`
	if !force {
		// Both IS NULL arms are load-bearing, not defensive: in SQL a
		// comparison against NULL yields NULL, which is falsy, so a row
		// missing the key would never match `<>` and would be skipped
		// forever. Rows predating meta_size therefore re-extract once,
		// which is the intended backfill.
		q += ` AND (meta_mtime IS NULL OR meta_mtime <> mtime
		            OR meta_size IS NULL OR meta_size <> size)`
	}
	rows, err := s.db.QueryContext(ctx, q, library)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileRow
	for rows.Next() {
		var r FileRow
		r.Library = library
		if err := rows.Scan(&r.ID, &r.Path, &r.Mtime, &r.Size, &r.Csig); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Patch is one file's metadata change. Set values are written; Unset
// keys are removed (absent = schemaless). ReplaceSubdocs, set by the
// scanner, replaces the video/audio/photo objects wholesale rather than
// deep-merging them, so a re-extract drops stale sub-keys.
type Patch struct {
	ID             string
	Set            map[string]any
	Unset          []string
	ReplaceSubdocs bool
}

// ApplyPatches applies metadata patches to the doc column in one
// transaction. Each becomes a JSON merge patch (Set → value, Unset →
// null, which json_patch removes); when ReplaceSubdocs is set the three
// type subdocuments are removed first so the patch re-adds only the
// active one fresh.
func (s *Store) ApplyPatches(ctx context.Context, patches []Patch) error {
	if len(patches) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const plain = `UPDATE files SET doc = json_patch(doc, json(?)) WHERE id = ?`
	const replace = `UPDATE files SET doc = json_patch(
		json_remove(doc, '$.video', '$.audio', '$.photo'), json(?)) WHERE id = ?`
	for _, p := range patches {
		m := make(map[string]any, len(p.Set)+len(p.Unset))
		for k, v := range p.Set {
			m[k] = v
		}
		for _, k := range p.Unset {
			m[k] = nil
		}
		buf, err := json.Marshal(m)
		if err != nil {
			return err
		}
		stmt := plain
		if p.ReplaceSubdocs {
			stmt = replace
		}
		if _, err := tx.ExecContext(ctx, stmt, string(buf), p.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ResolveFiles returns the id/library/path of files matching a WHERE
// clause, capped at limit+1 rows (so the caller can detect overflow).
func (s *Store) ResolveFiles(ctx context.Context, where string, args []any, limit int) ([]FileRow, error) {
	q := `SELECT id, library, doc->>'path', COALESCE(doc->>'type','') FROM files`
	if where != "" {
		q += " WHERE " + where
	}
	q += " LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileRow
	for rows.Next() {
		var r FileRow
		if err := rows.Scan(&r.ID, &r.Library, &r.Path, &r.Type); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FileMtimes returns the current mtime for each of the given ids (cache
// prune cross-references thumbnails against live files).
func (s *Store) FileMtimes(ctx context.Context, ids []string) (map[string]int64, error) {
	out := make(map[string]int64, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	q := `SELECT id, doc->>'mtime' FROM files WHERE id IN (` + placeholders(len(ids)) + `)`
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var mtime int64
		if err := rows.Scan(&id, &mtime); err != nil {
			return nil, err
		}
		out[id] = mtime
	}
	return out, rows.Err()
}

// FileIDsForLibrary returns every file id in library, unfiltered. Used by
// the per-library "Clear hover preview cache" action to build the id set
// thumbcache.ClearHoverCache scopes its directory walk to — library
// membership is this package's to know, not thumbcache's, so the id set is
// resolved here and handed over already built.
func (s *Store) FileIDsForLibrary(ctx context.Context, library string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM files WHERE library = ?`, library)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// MapPoint is one entry in the map-search dot set: a place, and how many
// files are there.
//
// **An entry is not always one file.** Below the server's cap it is, and Count
// is left zero so it is omitted from the wire entirely rather than repeating
// "1" twenty thousand times -- absent means one file. Above the cap,
// coordinates are grouped onto a grid and an entry stands for everything in
// its cell, which is what keeps the response proportional to grid resolution
// rather than to library size.
//
// ID is therefore "the file, when this entry is exactly one file" and is
// omitted otherwise -- an aggregate is not any one of the files it covers. It
// is also, at 24 hex characters, the largest of the fields, so leaving it off
// is most of why an aggregated response is small.
type MapPoint struct {
	ID    string  `json:"id,omitempty"`
	Lon   float64 `json:"lon"`
	Lat   float64 `json:"lat"`
	Count int     `json:"count,omitempty"`
}

// GeoExtent is how many geotagged files match, and the box they occupy.
//
// One index-served pass, used to pick a grid before deciding whether to
// aggregate at all. Min/Max read NULL for an empty match, which is why they
// are nullable rather than zero -- 0,0 is a real place in the Gulf of Guinea.
type GeoExtent struct {
	Count                          int64
	MinLat, MaxLat, MinLon, MaxLon sql.NullFloat64
}

// LatSpan and LonSpan are the extent's height and width in degrees, 0 when it
// holds nothing.
func (e GeoExtent) LatSpan() float64 {
	if !e.MinLat.Valid || !e.MaxLat.Valid {
		return 0
	}
	return e.MaxLat.Float64 - e.MinLat.Float64
}

func (e GeoExtent) LonSpan() float64 {
	if !e.MinLon.Valid || !e.MaxLon.Valid {
		return 0
	}
	return e.MaxLon.Float64 - e.MinLon.Float64
}

// GeoPointExtent returns the count and bounding box of the geotagged files
// matching the WHERE clause. Served by idx_files_gps.
func (s *Store) GeoPointExtent(ctx context.Context, where string, args []any) (GeoExtent, error) {
	q := `SELECT count(*), min(gps_lat), max(gps_lat), min(gps_lon), max(gps_lon) FROM files`
	if where != "" {
		q += " WHERE " + where
	}
	var e GeoExtent
	err := s.db.QueryRowContext(ctx, q, args...).Scan(
		&e.Count, &e.MinLat, &e.MaxLat, &e.MinLon, &e.MaxLon)
	return e, err
}

// GeoCells groups the matching coordinates onto a grid of `grid`-degree cells
// and returns one point per occupied cell, plus the total files covered.
//
// This is what bounds the response: the row count is the number of *occupied
// cells*, so a library of a million geotagged files costs the same to plot as
// one with twenty thousand.
//
// Two details are load-bearing:
//
//   - **The emitted coordinate is the centroid, not the cell centre.** A lone
//     photo must sit where it was taken rather than snapping to an invisible
//     lattice, which is visible the moment a map is zoomed in on one dot.
//   - **The grid is anchored at -90/-180 by shifting into positive space
//     before truncating.** That does two jobs: `cast(x AS INTEGER)` truncates
//     toward zero, which is not floor for negative coordinates and would fold
//     the two cells either side of the equator and the prime meridian into
//     one; and with the ladder of 180/2^n sizes the boundaries land exactly on
//     ±180, so no cell can straddle the antimeridian -- which is what would
//     make avg(gps_lon) average 179 and -179 into 0.
func (s *Store) GeoCells(ctx context.Context, where string, args []any, grid float64) ([]MapPoint, int64, error) {
	if grid <= 0 {
		return nil, 0, fmt.Errorf("grid must be positive, got %g", grid)
	}
	q := `SELECT count(*), avg(gps_lat), avg(gps_lon), min(id) FROM files`
	if where != "" {
		q += " WHERE " + where
	}
	// The GROUP BY placeholders follow the WHERE args: they appear later in
	// the statement text, which is the order the driver binds them in.
	q += ` GROUP BY cast((gps_lat + 90) / ? AS INTEGER), cast((gps_lon + 180) / ? AS INTEGER)`
	args = append(append([]any{}, args...), grid, grid)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []MapPoint
	var total int64
	for rows.Next() {
		var p MapPoint
		var id sql.NullString
		if err := rows.Scan(&p.Count, &p.Lat, &p.Lon, &id); err != nil {
			return nil, 0, err
		}
		// An id only means something when the cell holds exactly one file.
		if p.Count == 1 && id.Valid {
			p.ID = id.String
		}
		total += int64(p.Count)
		out = append(out, p)
	}
	return out, total, rows.Err()
}

// GeoPoints returns the id and coordinates of the files matching the
// WHERE clause (from search.BuildWhere), for plotting the map-search
// dots. The library scope and the "has coordinates" guard both come from
// the clause (Query.Library + Query.HasGPS) rather than being hardcoded
// here, so the dots can be narrowed by the caller's other filters — a
// map of the current result set, not of the whole library.
//
// One row per file, and therefore unbounded — which is why callers do not
// reach for it directly. The handler asks GeoPointExtent how many there are
// and switches to GeoCells above a cap, because "the payload is tiny per
// file" stops being true somewhere between the 20,864 points a 70k-file
// library produces and the million a large one would.
func (s *Store) GeoPoints(ctx context.Context, where string, args []any) ([]MapPoint, error) {
	q := `SELECT id, gps_lon, gps_lat FROM files`
	if where != "" {
		q += " WHERE " + where
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MapPoint
	for rows.Next() {
		var p MapPoint
		if err := rows.Scan(&p.ID, &p.Lon, &p.Lat); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// BatchSummaryRow holds the raw distinct-value sets for a selection,
// mirroring the fields the bulk-edit form pre-populates. The *Null
// flags report whether any selected file is missing that field — an
// absent value is itself a distinct state (e.g. "9 files with no
// comment + 1 with one" must summarize as mixed, not uniform), so
// callers must fold *Null into their common/mixed decision alongside
// the distinct value slice.
type BatchSummaryRow struct {
	Count           int64
	Editable        int64
	Genre           []string
	GenreNull       bool
	Artist          []string
	ArtistNull      bool
	Album           []string
	AlbumNull       bool
	AlbumArtist     []string
	AlbumArtistNull bool
	Comment         []string
	CommentNull     bool
	Date            []string
	DateNull        bool
	Rating          []int
	RatingNull      bool
	// Counts per media kind ("video"/"photo"/"audio"), so a caller can
	// tell a photos-only selection (which has a narrower editable field
	// set) from a mixed one. Kinds with no files are absent.
	Kinds map[string]int64
}

// BatchSummary computes, in one pass over the selection, the total
// count, how many are in editable libraries, the per-kind counts, and
// each bulk-editable field's distinct present values plus whether any
// file lacks it.
func (s *Store) BatchSummary(ctx context.Context, where string, args []any, editableLibs []string) (BatchSummaryRow, error) {
	editCond := "0"
	if len(editableLibs) > 0 {
		editCond = "CASE WHEN library IN (" + placeholders(len(editableLibs)) + ") THEN 1 ELSE 0 END"
	}
	q := `SELECT count(*), COALESCE(sum(` + editCond + `),0),
		COALESCE(sum(type = 'video'),0), COALESCE(sum(type = 'photo'),0), COALESCE(sum(type = 'audio'),0),
		json_group_array(DISTINCT genre)        FILTER (WHERE genre IS NOT NULL), max(genre IS NULL),
		json_group_array(DISTINCT artist)       FILTER (WHERE artist IS NOT NULL), max(artist IS NULL),
		json_group_array(DISTINCT album)        FILTER (WHERE album IS NOT NULL), max(album IS NULL),
		json_group_array(DISTINCT album_artist) FILTER (WHERE album_artist IS NOT NULL), max(album_artist IS NULL),
		json_group_array(DISTINCT comment)      FILTER (WHERE comment IS NOT NULL), max(comment IS NULL),
		json_group_array(DISTINCT date)         FILTER (WHERE date IS NOT NULL), max(date IS NULL),
		json_group_array(DISTINCT rating)       FILTER (WHERE rating IS NOT NULL), max(rating IS NULL)
		FROM files`
	if where != "" {
		q += " WHERE " + where
	}
	// Args order: editable-libs (in the SELECT) precede the WHERE args.
	full := make([]any, 0, len(editableLibs)+len(args))
	for _, l := range editableLibs {
		full = append(full, l)
	}
	full = append(full, args...)

	var row BatchSummaryRow
	var genre, artist, album, albumArtist, comment, date, rating sql.NullString
	var genreNull, artistNull, albumNull, albumArtistNull, commentNull, dateNull, ratingNull sql.NullInt64
	var nVideo, nPhoto, nAudio int64
	if err := s.db.QueryRowContext(ctx, q, full...).Scan(
		&row.Count, &row.Editable, &nVideo, &nPhoto, &nAudio,
		&genre, &genreNull, &artist, &artistNull, &album, &albumNull,
		&albumArtist, &albumArtistNull, &comment, &commentNull, &date, &dateNull, &rating, &ratingNull,
	); err != nil {
		return row, err
	}
	row.Kinds = map[string]int64{}
	for kind, n := range map[string]int64{"video": nVideo, "photo": nPhoto, "audio": nAudio} {
		if n > 0 {
			row.Kinds[kind] = n
		}
	}
	row.Genre, row.GenreNull = jsonStrs(genre), isNull(genreNull)
	row.Artist, row.ArtistNull = jsonStrs(artist), isNull(artistNull)
	row.Album, row.AlbumNull = jsonStrs(album), isNull(albumNull)
	row.AlbumArtist, row.AlbumArtistNull = jsonStrs(albumArtist), isNull(albumArtistNull)
	row.Comment, row.CommentNull = jsonStrs(comment), isNull(commentNull)
	row.Date, row.DateNull = jsonStrs(date), isNull(dateNull)
	row.Rating, row.RatingNull = jsonInts(rating), isNull(ratingNull)
	return row, nil
}

// isNull converts the max(field IS NULL) aggregate (0/1, or SQL NULL
// when the selection is empty) into a plain bool.
func isNull(n sql.NullInt64) bool {
	return n.Valid && n.Int64 != 0
}

// TreeChild is one directory entry under a tree prefix.
type TreeChild struct {
	Name        string
	Files       int
	HasChildren bool
}

// TreeChildren returns the immediate child directories of prefix within
// a library: for each first path segment below the prefix, the file
// count and whether it has further subdirectories. One level per call
// (lazy tree navigation) — never loads all paths.
func (s *Store) TreeChildren(ctx context.Context, library, prefix string) ([]TreeChild, error) {
	// rel = path with the prefix stripped; child = its first segment;
	// hasChildren = another '/' exists below that segment.
	const q = `
WITH rel AS (
  SELECT substr(path, length(?)+1) AS r
  FROM files WHERE library = ? AND substr(path, 1, length(?)) = ?
)
SELECT CASE WHEN instr(r,'/')>0 THEN substr(r,1,instr(r,'/')-1) ELSE r END AS child,
       count(*) AS files,
       max(CASE WHEN instr(substr(r, instr(r,'/')+1), '/')>0 THEN 1 ELSE 0 END) AS has_children
FROM rel
WHERE instr(r,'/') > 0
GROUP BY child
ORDER BY child`
	rows, err := s.db.QueryContext(ctx, q, prefix, library, prefix, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TreeChild
	for rows.Next() {
		var c TreeChild
		var hc int
		if err := rows.Scan(&c.Name, &c.Files, &hc); err != nil {
			return nil, err
		}
		c.HasChildren = hc != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

// pathLookupChunk bounds how many paths go into one IN (...) clause.
// SQLite's compiled variable limit is the constraint; the batch here is a
// whole tool result rather than a scan batch, so it has to chunk itself.
const pathLookupChunk = 400

// FileIDsByPaths maps library-relative paths to record ids for one library,
// keyed by path. Paths with no record are simply absent.
//
// It is the batch form of FileIDByPath, for tools that discover files on the
// filesystem and need to rejoin them to the index — internal/similar drives
// czkawka, which reports absolute paths and knows nothing about record ids.
// The ids are what let a result feed the existing id-based bulk actions
// (delete/move) unchanged.
func (s *Store) FileIDsByPaths(ctx context.Context, library string, paths []string) (map[string]string, error) {
	out := make(map[string]string, len(paths))
	for start := 0; start < len(paths); start += pathLookupChunk {
		end := min(start+pathLookupChunk, len(paths))
		chunk := paths[start:end]

		args := make([]any, 0, len(chunk)+1)
		args = append(args, library)
		for _, p := range chunk {
			args = append(args, p)
		}
		rows, err := s.db.QueryContext(ctx,
			`SELECT path, id FROM files WHERE library = ? AND path IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var path, id string
			if err := rows.Scan(&path, &id); err != nil {
				rows.Close()
				return nil, err
			}
			out[path] = id
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// placeholders returns "?,?,...,?" with n placeholders.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// jsonExtractID pulls the id back out of a marshaled File document for
// the id primary-key column (kept in sync with doc.$.id).
func jsonExtractID(doc []byte) string {
	var v struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(doc, &v)
	return v.ID
}

// jsonStrs decodes a json_group_array result into a string slice.
func jsonStrs(ns sql.NullString) []string {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	var out []string
	_ = json.Unmarshal([]byte(ns.String), &out)
	return out
}

// jsonInts decodes a json_group_array result into an int slice.
func jsonInts(ns sql.NullString) []int {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	var out []int
	_ = json.Unmarshal([]byte(ns.String), &out)
	return out
}

// csigProbeChunk bounds how many signatures go into one IN (...) clause.
// SQLite's host-parameter limit is high on current builds but not
// guaranteed, and a caller is free to hand this more than the HTTP layer
// would accept, so chunking here rather than trusting the limit.
const csigProbeChunk = 500

// KnownCsigs returns the subset of csigs that already name a file in the
// given library. It answers set membership — "which of these do you
// already have" — and deliberately returns signatures rather than file
// records: an upload client is deciding what to skip, and shipping the
// matching documents back would send megabytes to answer a question that
// is a list of booleans.
//
// Scoped to one library on purpose. A probe across every library would
// let a caller learn that content exists somewhere they cannot read,
// which is a disclosure the search API is careful not to make.
//
// An empty or all-blank input returns nil, not an error: "I have nothing
// to ask about" is a normal state for an incremental backup.
func (s *Store) KnownCsigs(ctx context.Context, library string, csigs []string) ([]string, error) {
	// De-duplicate first. A camera roll routinely holds the same asset
	// twice, and the caller should not pay for asking twice.
	seen := make(map[string]bool, len(csigs))
	var want []string
	for _, c := range csigs {
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		want = append(want, c)
	}
	if len(want) == 0 {
		return nil, nil
	}

	var out []string
	for start := 0; start < len(want); start += csigProbeChunk {
		end := min(start+csigProbeChunk, len(want))
		batch := want[start:end]

		args := make([]any, 0, len(batch)+1)
		args = append(args, library)
		for _, c := range batch {
			args = append(args, c)
		}
		q := `SELECT DISTINCT csig FROM files
WHERE library = ? AND csig IN (` + strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",") + `)`
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FileByCsigSize returns a file in library whose content signature and size
// both match, if one exists. It is the binding half of upload dedupe: the
// probe (KnownCsigs) is advisory and answers from whatever the client
// guessed, while this runs against the bytes the server actually received.
//
// Size is part of the test, not decoration. csig is 128 bits over the size
// plus 128 KiB of samples, so it is a candidate and not a proof; requiring
// an exact size match is what makes a false positive implausible rather
// than merely unlikely. Both columns are indexed and generated.
func (s *Store) FileByCsigSize(ctx context.Context, library, csig string, size int64) (File, bool, error) {
	if csig == "" || size <= 0 {
		return File{}, false, nil
	}
	var doc string
	err := s.db.QueryRowContext(ctx,
		`SELECT doc FROM files WHERE library = ? AND csig = ? AND size = ? LIMIT 1`,
		library, csig, size).Scan(&doc)
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, false, nil
	}
	if err != nil {
		return File{}, false, err
	}
	var f File
	if err := json.Unmarshal([]byte(doc), &f); err != nil {
		return File{}, false, fmt.Errorf("decoding file document: %w", err)
	}
	return f, true, nil
}

// FileByLibraryPath returns the full file record at (library, path), if
// one exists. Unlike FileIDByPath (which returns only the id, for a
// caller that already has the record's other fields) this is for the
// collection-import matcher's rung-1/3 lookup, which needs Csig itself to
// tell the two rungs apart: the file is still exactly where the export
// said (library, path both agree) either way, and Csig tells the caller
// whether the bytes are also unchanged (rung 1) or were rewritten since
// (rung 3, e.g. by the metadata edit stage 3 makes routine).
func (s *Store) FileByLibraryPath(ctx context.Context, library, path string) (File, bool, error) {
	if library == "" || path == "" {
		return File{}, false, nil
	}
	var doc string
	err := s.db.QueryRowContext(ctx,
		`SELECT doc FROM files WHERE library = ? AND path = ?`, library, path).Scan(&doc)
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, false, nil
	}
	if err != nil {
		return File{}, false, err
	}
	var f File
	if err := json.Unmarshal([]byte(doc), &f); err != nil {
		return File{}, false, fmt.Errorf("decoding file document: %w", err)
	}
	return f, true, nil
}

// queryFiles runs a query expected to select a single `doc` column and
// decodes each row into a File. Shared by the collection-import matcher's
// three lookups below, which otherwise differ only in their WHERE clause.
func queryFiles(ctx context.Context, db *sql.DB, q string, args ...any) ([]File, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []File
	for rows.Next() {
		var doc string
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		var f File
		if err := json.Unmarshal([]byte(doc), &f); err != nil {
			return nil, fmt.Errorf("decoding file document: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// FilesByCsig returns every file whose content signature is csig, across
// the given libraries. It is the collection-import matcher's rung-2
// lookup (an export's csig, searched wherever the caller can read) —
// deliberately not scoped to one library like FileByCsigSize, and
// deliberately not requiring a size match: there are no "just received"
// bytes to check a claimed signature against here, only the exported
// record's own say-so, which the ladder treats as one unproven candidate
// among possibly several, not a verified match.
//
// csig is not unique — POST /files/dedupe's own doc says so outright, and
// DuplicateFiles exists because of it — so a library with duplicate bytes
// gives one signature multiple rows. Returning every match rather than the
// first is what lets the caller (matchImportItem) tell a clean hit from an
// ambiguous one instead of silently picking whichever row SQLite visits
// first.
//
// libraries == nil means no restriction (a global admin); a non-nil empty
// slice matches nothing (a non-admin who can read no library) — same
// convention as DuplicateFiles.
func (s *Store) FilesByCsig(ctx context.Context, csig string, libraries []string) ([]File, error) {
	if csig == "" || (libraries != nil && len(libraries) == 0) {
		return nil, nil
	}
	q := "SELECT doc FROM files WHERE csig = ?"
	args := []any{csig}
	if libraries != nil {
		q += " AND library IN (" + placeholders(len(libraries)) + ")"
		for _, l := range libraries {
			args = append(args, l)
		}
	}
	return queryFiles(ctx, s.db, q, args...)
}

// FilesByPath returns every file at path, in any of the given libraries —
// the collection-import matcher's rung-4 lookup, for when the library
// that held a file was renamed or re-created (so an exact (library, path)
// pair from the export no longer resolves) but the same relative path
// still exists somewhere the caller can read. Unlike FileIDByPath this is
// not scoped to one library and can return more than one row: the same
// relative path existing in two different libraries is exactly the
// ambiguity the caller needs to see and cannot resolve here.
//
// libraries == nil means no restriction; a non-nil empty slice matches
// nothing — same convention as FilesByCsig.
func (s *Store) FilesByPath(ctx context.Context, path string, libraries []string) ([]File, error) {
	if path == "" || (libraries != nil && len(libraries) == 0) {
		return nil, nil
	}
	q := "SELECT doc FROM files WHERE path = ?"
	args := []any{path}
	if libraries != nil {
		q += " AND library IN (" + placeholders(len(libraries)) + ")"
		for _, l := range libraries {
			args = append(args, l)
		}
	}
	return queryFiles(ctx, s.db, q, args...)
}

// FilesBySizeAndArchive returns every file matching size and at least one
// of the given archive fields (title/artist/album, case-insensitive
// equality), across the given libraries. The collection-import matcher's
// weakest rung — size alone is nearly meaningless on its own, so this
// requires at least one non-empty archive field to corroborate it and
// returns nothing if the exported item carried none. Callers should treat
// even a single result here as worth flagging rather than trusting
// silently, per the tracker item's own note on this rung.
//
// libraries == nil means no restriction; a non-nil empty slice matches
// nothing — same convention as FilesByCsig.
func (s *Store) FilesBySizeAndArchive(ctx context.Context, size int64, title, artist, album string, libraries []string) ([]File, error) {
	if size <= 0 || (libraries != nil && len(libraries) == 0) {
		return nil, nil
	}
	var ors []string
	args := []any{size}
	if title != "" {
		ors = append(ors, "title = ? COLLATE NOCASE")
		args = append(args, title)
	}
	if artist != "" {
		ors = append(ors, "artist = ? COLLATE NOCASE")
		args = append(args, artist)
	}
	if album != "" {
		ors = append(ors, "album = ? COLLATE NOCASE")
		args = append(args, album)
	}
	if len(ors) == 0 {
		return nil, nil // nothing to corroborate the size with
	}
	q := "SELECT doc FROM files WHERE size = ? AND (" + strings.Join(ors, " OR ") + ")"
	if libraries != nil {
		q += " AND library IN (" + placeholders(len(libraries)) + ")"
		for _, l := range libraries {
			args = append(args, l)
		}
	}
	return queryFiles(ctx, s.db, q, args...)
}
