// Package db manages the central tidecomb SQLite store. Each media
// file is one JSON document in the files.doc column; the fields that are
// filtered, sorted, or indexed are exposed as generated columns over
// that JSON, and full-text search is an FTS5 index kept in sync by
// triggers.
package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	sqlite "modernc.org/sqlite"
	sqlitelib "modernc.org/sqlite/lib"
)

// schemaVersion stamps the scan-derived schema (PRAGMA user_version).
// The files/FTS index is a derived index (files are the source of truth),
// so there is no migration framework for it: when this constant is bumped
// the store rebuilds the derived tables in the current shape, carrying each
// row's id and document across (see reshapeDerived). The control-plane tables (libraries/users/sessions) hold
// authoritative, non-derived state and are preserved across bumps — they
// are ensured with CREATE TABLE IF NOT EXISTS, never dropped here.
//
// Adding a field to the JSON document needs no bump (that is the point of
// the schemaless model). Adding a *generated column* needs no bump either
// — see ensureDerivedColumns, which adds missing ones in place, preserving
// record ids. Bump this only for changes a rescan must materialize: FTS
// tokenizer or trigger changes, or a different document layout.
const schemaVersion = 2

// Store wraps a SQLite database. One JSON document per media file lives
// in `files`; library definitions and per-library stats live in
// `libraries`; auth state lives in `users` and `sessions`.
type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the SQLite database at path, applies
// the runtime pragmas, and ensures the schema is present and current.
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("creating database directory %s: %w", dir, err)
		}
	}
	// _pragma params apply to every pooled connection: WAL lets readers
	// run concurrently with the single writer, and busy_timeout makes
	// writers wait rather than fail with SQLITE_BUSY under contention.
	//
	// _txlock=immediate makes every BeginTx a BEGIN IMMEDIATE, which takes
	// the write lock at BEGIN — under busy_timeout. A deferred transaction
	// takes it at its first write instead, and once it holds a read
	// snapshot SQLite will not wait there: it fails at once with BUSY (or
	// BUSY_SNAPSHOT when another writer committed since). Two library scans
	// side by side failed exactly so, indexing nothing (TC-0184). Every
	// BeginTx caller in this package writes, so taking the lock up front
	// costs nothing; a read-only transaction would belong on a plain query.
	dsn := "file:" + path +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)" +
		"&_txlock=immediate"
	sdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening SQLite at %s: %w", path, err)
	}
	if err := sdb.Ping(); err != nil {
		sdb.Close()
		return nil, fmt.Errorf("opening SQLite at %s: %w", path, err)
	}
	s := &Store{db: sdb}
	if err := s.ensureSchema(context.Background()); err != nil {
		sdb.Close()
		return nil, fmt.Errorf("ensuring schema: %w", err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// JournalMode reports the journal mode the database is actually in. Open
// asks for WAL, but SQLite falls back to a rollback journal without an
// error where WAL's shared memory cannot work (some network and FUSE
// filesystems), and in that mode readers block a writer's commit — the
// dashboard's polling alone can then fail writes with SQLITE_BUSY. The
// server checks it at startup and warns (TC-0184).
func (s *Store) JournalMode(ctx context.Context) (string, error) {
	var mode string
	err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode)
	return mode, err
}

// DB exposes the underlying handle (for tests).
func (s *Store) DB() *sql.DB { return s.db }

// ensureSchema brings the database up to date on open. It always ensures
// the control-plane tables (libraries/users/sessions) exist, reconciles a
// legacy stats-only libraries table, then brings the scan-derived index to
// the current shape if the stamped user_version differs from
// schemaVersion. It also sweeps expired sessions.
func (s *Store) ensureSchema(ctx context.Context) error {
	if err := s.reconcileLibraries(ctx); err != nil {
		return err
	}
	if err := s.reconcileUploadSessions(ctx); err != nil {
		return err
	}
	if err := s.reconcileArtworkLookups(ctx); err != nil {
		return err
	}
	if err := s.reconcileLibraryDaily(ctx); err != nil {
		return err
	}
	if err := s.reconcileCollections(ctx); err != nil {
		return err
	}
	if err := s.reconcileUsers(ctx); err != nil {
		return err
	}
	if err := s.reconcileEncodingProfiles(ctx); err != nil {
		return err
	}
	if err := s.reconcileSessions(ctx); err != nil {
		return err
	}
	if err := s.reconcileDeviceTokens(ctx); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, controlPlaneSchemaSQL); err != nil {
		return err
	}
	// Runs after controlPlaneSchemaSQL so a brand-new database already has
	// the encoding_profiles table to seed into; after reconcileEncodingProfiles
	// so an upgraded database has already migrated any pre-existing rows'
	// quality->crf before this adds four more alongside them. Both paths
	// share the one SettingEncodingProfilesSeeded marker, so this only ever
	// runs once per database regardless of which path got it here.
	if err := s.seedEncodingProfilesOnce(ctx); err != nil {
		return err
	}

	var ver int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil {
		return err
	}
	if ver != schemaVersion {
		has, err := s.tableExists(ctx, "files")
		if err != nil {
			return err
		}
		if has {
			if err := s.reshapeDerived(ctx); err != nil {
				return fmt.Errorf("reshaping the derived index: %w", err)
			}
		} else {
			// No index yet (a new database, or one whose derived half was
			// removed): create it outright. Clear any orphaned FTS/triggers
			// first so the create cannot collide with them.
			if _, err := s.db.ExecContext(ctx, derivedDropSQL); err != nil {
				return err
			}
			if _, err := s.db.ExecContext(ctx, derivedSchemaSQL()); err != nil {
				return err
			}
		}
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			return err
		}
	}
	if err := s.ensureDerivedColumns(ctx); err != nil {
		return err
	}
	// After the columns exist, never before: an index on a generated column
	// cannot be created until the column is there. See lateDerivedIndexSQL
	// for why this runs on every open rather than living in filesIndexSQL.
	hadSortIndex, err := s.indexExists(ctx, "idx_files_lib_sortdate")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, lateDerivedIndexSQL); err != nil {
		return fmt.Errorf("ensuring derived indexes: %w", err)
	}
	// A library-leading sort index ties with idx_files_no_gps unless the
	// planner has statistics (see the note on it in schema.go), so a database
	// that has just gained it is analyzed once here, not left until the
	// scheduler's next pass. Idempotent: a later open finds the index.
	if !hadSortIndex {
		if err := s.Analyze(ctx); err != nil {
			return err
		}
	}
	// Sweep on open as well as on the scheduler's timer. Open is not a
	// sufficient trigger — a server up for a month never reaches here
	// again, which is why the scheduled job exists — but it is still a
	// correct one, and it covers the short-lived CLI processes that never
	// start a scheduler at all.
	_, err = s.SweepSessions(ctx)
	return err
}

// Analyze refreshes the query planner's statistics (ANALYZE). The planner needs
// them to choose between indexes that look equal: without them idx_files_lib_sortdate
// beats the smaller idx_files_no_gps for the "needs location" filter. It reads
// every index once (about 160 ms per 100k files) and writes only sqlite_stat1, so
// it is safe beside readers. PRAGMA optimize is not a substitute: measured, it
// leaves that choice wrong.
func (s *Store) Analyze(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, "ANALYZE"); err != nil {
		return fmt.Errorf("analyzing: %w", err)
	}
	return nil
}

// indexExists reports whether an index of that name is present.
func (s *Store) indexExists(ctx context.Context, name string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&n)
	return n > 0, err
}

// tableExists reports whether a table of that name is present.
func (s *Store) tableExists(ctx context.Context, name string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n)
	return n > 0, err
}

// reshapeDerived rebuilds the files table in the current shape while
// carrying every row's id and doc across, then recreates the indexes, the
// FTS index and its triggers.
//
// This is what a schemaVersion bump does, and the id-preserving part is
// the whole point. The derived index is disposable in *content* — a
// rescan can always re-derive the documents from the files themselves —
// but it is not disposable in *identity*: collection_items.file_id
// references files.id, and collection membership exists nowhere else (it
// is not written into the files, the way ratings and tags are). Dropping
// the table and re-adding rows by rescan would mint fresh ids and silently
// empty every collection. Future id-based associations — playlists, mobile
// sync state — would go the same way.
//
// Because generated columns are computed from doc on read, copying (id,
// doc) is sufficient to materialize the new shape: every generated column,
// including newly added ones, is populated by the copy itself with no
// rescan. What a reshape deliberately does NOT do is re-derive the
// documents; if a change requires that (the extractor now reads a field
// differently), follow it with `tidecomb scan --refresh-all`, which rewrites
// documents in place and also preserves ids.
func (s *Store) reshapeDerived(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Triggers and the FTS table both reference files by name; drop them
	// before the table swap so the rename cannot rewrite them and the
	// recreate cannot collide.
	if _, err := tx.ExecContext(ctx, derivedDropAuxSQL); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, filesTable("files_reshape")); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO files_reshape(id, doc) SELECT id, doc FROM files`); err != nil {
		return err
	}
	// Dropping the old table takes its indexes with it, freeing their names.
	if _, err := tx.ExecContext(ctx, `DROP TABLE files`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE files_reshape RENAME TO files`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, filesIndexSQL+ftsSchemaSQL+keywordsSchemaSQL); err != nil {
		return err
	}
	// The triggers only maintain the FTS index going forward; the rows
	// copied above predate them, so populate it from the table.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO files_fts(files_fts) VALUES('rebuild')`); err != nil {
		return err
	}
	// Same for the keyword index: the copied rows predate its triggers, so
	// flatten each document's keywords array into it directly.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO file_keywords(file_id, keyword)
		   SELECT files.id, je.value
		   FROM files, json_each(files.doc, '$.keywords') je`); err != nil {
		return err
	}
	return tx.Commit()
}

// lateDerivedColumns are generated columns added to `files` after the
// schema was first stamped, so a database created by an older build can
// lack them. Each entry must also appear in derivedSchemaSQL — this list
// only exists to repair tables that predate it.
//
// A generated column is a pure function of files.doc, so adding one is
// cheap and lossless: SQLite computes it on read, existing rows light up
// the moment the column exists, and no data is rewritten. That is why this
// is an ALTER and not a schemaVersion bump. A bump would drop and rebuild
// the whole derived index, minting fresh record ids — which would strand
// every collection_items.file_id, since collection membership lives only
// in the database and cannot be recovered from the files. Bumping is still
// right for changes a rescan must materialize; it is overkill here.
//
// Rows predating a new column read NULL for it, which is exactly what the
// pending-file predicate treats as "needs extraction", so the backfill
// happens on the next scan without any special handling.
var lateDerivedColumns = []struct{ name, def string }{
	{"size", "INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.size')) VIRTUAL"},
	{"meta_size", "INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.meta_size')) VIRTUAL"},
	{"keywords_text", "TEXT GENERATED ALWAYS AS (json_extract(doc,'$.keywords')) VIRTUAL"},
	{"csig", "TEXT GENERATED ALWAYS AS (json_extract(doc,'$.csig')) VIRTUAL"},
	// [1] is latitude and [0] is longitude -- GeoJSON's order. See the
	// filesTableSQL definitions, which must stay identical to these.
	{"gps_lat", "REAL GENERATED ALWAYS AS (json_extract(doc,'$.gps.coordinates[1]')) VIRTUAL"},
	{"gps_lon", "REAL GENERATED ALWAYS AS (json_extract(doc,'$.gps.coordinates[0]')) VIRTUAL"},
	// Must stay identical to the filesTableSQL definitions — see schema.go.
	{"has_chapters", "INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.video.chapters') IS NOT NULL) VIRTUAL"},
	{"has_subtitles", "INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.video.subtitles') IS NOT NULL OR json_extract(doc,'$.audio.subtitles') IS NOT NULL) VIRTUAL"},
	{"has_cover", "INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.video.cover_stream') IS NOT NULL OR json_extract(doc,'$.audio.has_cover') IS NOT NULL) VIRTUAL"},
	// The date sort key (TC-0142). Built from sortDateSQL so it cannot drift
	// from the filesTableSQL definition.
	{"sort_date", "TEXT GENERATED ALWAYS AS (" + sortDateSQL + ") VIRTUAL"},
}

// ensureDerivedColumns adds any lateDerivedColumns the files table is
// missing. Guarded by the current column set, so it is a no-op on a
// freshly created table and on every subsequent open.
func (s *Store) ensureDerivedColumns(ctx context.Context) error {
	// PRAGMA table_info omits generated columns; table_xinfo lists them.
	rows, err := s.db.QueryContext(ctx, "PRAGMA table_xinfo(files)")
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		// cid, name, type, notnull, dflt_value, pk, hidden
		var cid, notnull, pk, hidden int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk, &hidden); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, c := range lateDerivedColumns {
		if have[c.name] {
			continue
		}
		if _, err := s.db.ExecContext(ctx,
			fmt.Sprintf("ALTER TABLE files ADD COLUMN %s %s", c.name, c.def)); err != nil {
			return fmt.Errorf("adding generated column %s: %w", c.name, err)
		}
	}
	return nil
}

// reconcileLibraries handles two migrations of the control-plane
// libraries table, both keyed off PRAGMA table_info:
//
//   - The one-time transition from the old stats-only table
//     (id/name/file_count/total_size/last_scan) to the current shape that
//     also stores library configuration. The old table held only derived
//     stats, so dropping it loses nothing authoritative; it is then
//     recreated with the full shape by controlPlaneSchemaSQL. Detected by
//     the absence of the config-carrying `path` column.
//   - Adding config columns to tables created before they existed, driven
//     by lateLibraryColumns. Each `ALTER TABLE ADD COLUMN` is
//     idempotent-by-guard: it runs only when the column is absent. Every
//     one of them takes a NOT NULL default matching the "empty means the
//     built-in default" convention, so an upgraded row needs no backfill.
//   - Dropping `convert_mov`, the retired on-scan MOV→MP4 sweep option.
//     Guarded the same way, in the opposite direction: it runs only when the
//     column is still present. Container conversion is now the deliberate
//     `tidecomb convert` action, never an ingest step, so no setting remains.
//
// (The older `removable` column is by contrast left in place and simply
// unreferenced. The difference is deliberate rather than inconsistent: no
// query names either column, so both are inert, but `convert_mov` is dropped
// because a stale `1` in it reads as a library still opted in to a behavior
// that no longer exists — a misleading row for anyone inspecting the DB.)
func (s *Store) reconcileLibraries(ctx context.Context) error {
	have, exists, err := s.tableColumns(ctx, "libraries")
	if err != nil {
		return err
	}
	if !exists {
		return nil // created with the full shape by controlPlaneSchemaSQL
	}
	if !have["path"] {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE libraries"); err != nil {
			return err
		}
		return nil // recreated with the full shape (incl. columns) by controlPlaneSchemaSQL
	}
	if err := s.addMissingColumns(ctx, "libraries", have, lateLibraryColumns); err != nil {
		return err
	}
	if have["convert_mov"] {
		if _, err := s.db.ExecContext(ctx,
			"ALTER TABLE libraries DROP COLUMN convert_mov"); err != nil {
			return err
		}
	}
	return nil
}

// reconcileCollections adds collections columns that reached the schema
// after the table did. Collections are control-plane, so a schemaVersion
// bump never reshapes them and a new column would otherwise exist only on
// databases created after it was written — while every existing user's
// collections silently kept the old shape.
func (s *Store) reconcileCollections(ctx context.Context) error {
	have, exists, err := s.tableColumns(ctx, "collections")
	if err != nil {
		return err
	}
	if !exists {
		return nil // created with the full shape by controlPlaneSchemaSQL
	}
	return s.addMissingColumns(ctx, "collections", have, lateCollectionColumns)
}

// reconcileUsers adds users columns that reached the schema after the
// table did. Accounts are control-plane: a schemaVersion bump never
// reshapes them, so a guarded ALTER is the only way an existing server's
// accounts gain a column.
func (s *Store) reconcileUsers(ctx context.Context) error {
	have, exists, err := s.tableColumns(ctx, "users")
	if err != nil {
		return err
	}
	if !exists {
		return nil // created with the full shape by controlPlaneSchemaSQL
	}
	return s.addMissingColumns(ctx, "users", have, lateUserColumns)
}

// reconcileSessions adds the sessions columns and gives every row that lacks
// one a public id. The backfill runs on every open, so a session written by an
// older build after a downgrade is still listable and revocable.
func (s *Store) reconcileSessions(ctx context.Context) error {
	have, exists, err := s.tableColumns(ctx, "sessions")
	if err != nil || !exists {
		return err
	}
	if err := s.addMissingColumns(ctx, "sessions", have, lateSessionColumns); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		"UPDATE sessions SET public_id = lower(hex(randomblob(12))) WHERE public_id = ''")
	return err
}

// reconcileDeviceTokens adds idle_expiry. Tokens made with the default
// lifetime (365 days, give or take the two clock reads at creation) become
// idle-expiry ones; a chosen number of days stays a fixed date. The backfill
// must run only with the ALTER, so both share a transaction.
func (s *Store) reconcileDeviceTokens(ctx context.Context) error {
	have, exists, err := s.tableColumns(ctx, "device_tokens")
	if err != nil || !exists || have["idle_expiry"] {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		"ALTER TABLE device_tokens ADD COLUMN idle_expiry INTEGER NOT NULL DEFAULT 0",
		`UPDATE device_tokens SET idle_expiry = 1
		  WHERE expires_at > 0 AND abs(expires_at - created_at - 365*86400) <= 5`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("adding device_tokens column idle_expiry: %w", err)
		}
	}
	return tx.Commit()
}

// reconcileArtworkLookups adds artwork_lookups columns that reached the
// schema after the table did.
func (s *Store) reconcileArtworkLookups(ctx context.Context) error {
	have, exists, err := s.tableColumns(ctx, "artwork_lookups")
	if err != nil {
		return err
	}
	if !exists {
		return nil // created with the full shape by controlPlaneSchemaSQL
	}
	return s.addMissingColumns(ctx, "artwork_lookups", have, []struct{ name, def string }{
		{"fill", "TEXT NOT NULL DEFAULT ''"},
		{"error", "TEXT NOT NULL DEFAULT ''"},
	})
}

// reconcileUploadSessions adds upload_sessions columns that reached the
// schema after the table did. Unlike libraries there is no old shape to
// transition from, so this is only the guarded-ALTER half.
func (s *Store) reconcileUploadSessions(ctx context.Context) error {
	have, exists, err := s.tableColumns(ctx, "upload_sessions")
	if err != nil {
		return err
	}
	if !exists {
		return nil // created with the full shape by controlPlaneSchemaSQL
	}
	return s.addMissingColumns(ctx, "upload_sessions", have, lateUploadColumns)
}

// reconcileEncodingProfiles adds encoding_profiles columns that reached
// the schema after the table did — the codec field, added after the
// maintainer pointed out that the dashboard showed no way to see (or
// change) the quality number's meaning across h264 vs h265, only ever
// having shipped h265; and crf, added by the encode UI overhaul tracker
// item (2026-09-22) to replace the old low/medium/high quality enum with a
// raw, user-editable number.
//
// The crf backfill only ever runs once, on the transition from "no crf
// column at all" to "crf just added" — hadCRF is captured before
// addMissingColumns so that transition can still be detected afterward.
// Guarding on hadCRF rather than re-running the backfill on every open
// matters here specifically: unlike codec (whose empty-string default was
// already exactly what every existing profile's behavior was), a stale
// "quality" value has no safe default to fall back to on every open — it
// must be resolved to a real historical CRF exactly once, then the column
// that named it is gone.
func (s *Store) reconcileEncodingProfiles(ctx context.Context) error {
	have, exists, err := s.tableColumns(ctx, "encoding_profiles")
	if err != nil {
		return err
	}
	if !exists {
		return nil // created with the full shape by controlPlaneSchemaSQL
	}
	hadCRF := have["crf"]
	hadQuality := have["quality"]
	if err := s.addMissingColumns(ctx, "encoding_profiles", have, lateEncodingProfileColumns); err != nil {
		return err
	}
	if !hadCRF && hadQuality {
		if err := s.migrateEncodingProfileQualityToCRF(ctx); err != nil {
			return err
		}
	}
	return nil
}

// legacyQualityCRF is a frozen, independent copy of the old
// encodeprofile.Quality.CRF table, taken at the exact moment that type was
// deleted from that package (encode UI overhaul tracker item, 2026-09-22)
// — captured here rather than imported, deliberately: this migration must
// still work correctly after encodeprofile.Quality no longer exists at
// all, and the numbers it resolves are historical (what a given "low"/
// "medium"/"high" row actually meant when it was written), not the
// package's current defaults, which have since changed independently.
var legacyQualityCRF = map[string]map[string]int{
	"h264": {"high": 18, "medium": 23, "low": 28, "": 23},
	"h265": {"high": 22, "medium": 28, "low": 32, "": 28},
	"":     {"high": 22, "medium": 28, "low": 32, "": 28}, // '' codec resolved to h265 (encodeprofile.DefaultCodec)
}

// migrateEncodingProfileQualityToCRF resolves every existing profile's
// "quality" enum value (given its own "codec") to the CRF that value
// actually produced historically, writes it into the new crf column, and
// only then drops the now-meaningless quality column — mirroring
// reconcileLibraries' identical drop of convert_mov, for the identical
// reason: a stale "high"/"medium"/"low" left sitting in a column nothing
// reads any more would describe a behavior that no longer exists.
//
// Deliberately not a bulk UPDATE...CASE: an unmapped historical (codec,
// quality) pair — data this migration cannot actually produce given the
// values ever stored there, but a hand-edited or otherwise corrupt row is
// not impossible — resolves through legacyQualityCRF's own two-level
// fallback ("" per codec, then h265) rather than either erroring the whole
// migration or leaving a row at its zero-value CRF of 0 (near-lossless,
// nothing like any tier this table ever offered).
func (s *Store) migrateEncodingProfileQualityToCRF(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT id, codec, quality FROM encoding_profiles")
	if err != nil {
		return err
	}
	type legacyRow struct{ id, codec, quality string }
	var legacy []legacyRow
	for rows.Next() {
		var r legacyRow
		if err := rows.Scan(&r.id, &r.codec, &r.quality); err != nil {
			rows.Close()
			return err
		}
		legacy = append(legacy, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, r := range legacy {
		table, ok := legacyQualityCRF[r.codec]
		if !ok {
			table = legacyQualityCRF[""]
		}
		crf, ok := table[r.quality]
		if !ok {
			crf = table[""]
		}
		if _, err := s.db.ExecContext(ctx,
			"UPDATE encoding_profiles SET crf = ? WHERE id = ?", crf, r.id); err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx, "ALTER TABLE encoding_profiles DROP COLUMN quality")
	return err
}

// reconcileLibraryDaily adds activity-rollup columns that reached the schema
// after the table did.
func (s *Store) reconcileLibraryDaily(ctx context.Context) error {
	have, exists, err := s.tableColumns(ctx, "library_daily")
	if err != nil {
		return err
	}
	if !exists {
		return nil // created with the full shape by controlPlaneSchemaSQL
	}
	return s.addMissingColumns(ctx, "library_daily", have, lateDailyColumns)
}

// tableColumns reports which columns table has, and whether it exists at
// all. A missing table returns no columns and false rather than an error:
// controlPlaneSchemaSQL creates it with the full shape moments later, so
// there is nothing to reconcile.
func (s *Store) tableColumns(ctx context.Context, table string) (map[string]bool, bool, error) {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	exists := false
	have := map[string]bool{}
	for rows.Next() {
		exists = true
		var (
			cid, name, ctype string
			notNull, pk      int
			dfltValue        any
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dfltValue, &pk); err != nil {
			return nil, false, err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if err := rows.Close(); err != nil {
		return nil, false, err
	}
	return have, exists, nil
}

// addMissingColumns runs one guarded ALTER TABLE ADD COLUMN per column the
// table does not already have. Every such column carries a NOT NULL default
// matching the "empty means the built-in default" convention, so an
// upgraded row needs no backfill.
//
// table is interpolated rather than bound because SQLite takes no parameter
// in DDL; both call sites pass a compile-time constant.
func (s *Store) addMissingColumns(ctx context.Context, table string, have map[string]bool, cols []struct{ name, def string }) error {
	for _, c := range cols {
		if have[c.name] {
			continue
		}
		if _, err := s.db.ExecContext(ctx,
			fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, c.name, c.def)); err != nil {
			return fmt.Errorf("adding %s column %s: %w", table, c.name, err)
		}
	}
	return nil
}

// lateLibraryColumns are control-plane library config columns that reached
// the schema after the table did. Each is added in place by a guarded
// ALTER (see reconcileLibraries) rather than by a schemaVersion bump: a
// bump only ever reshapes the *derived* half, and these hold authoritative
// configuration that must survive untouched.
//
// A new library config column goes in both this list and the CREATE TABLE
// in controlPlaneSchemaSQL — the list upgrades existing databases, the
// CREATE covers fresh ones. Forgetting the list leaves every pre-existing
// installation failing on "no such column".
var lateLibraryColumns = []struct{ name, def string }{
	{"columns", "TEXT NOT NULL DEFAULT ''"},
	{"default_view", "TEXT NOT NULL DEFAULT ''"},
	{"default_sort", "TEXT NOT NULL DEFAULT ''"},
	{"default_sort_dir", "TEXT NOT NULL DEFAULT ''"},
	{"convert_quality", "TEXT NOT NULL DEFAULT ''"},
	{"diagnostics", "TEXT NOT NULL DEFAULT ''"},
	{"scan_schedule", "TEXT NOT NULL DEFAULT ''"},
	{"log_schedule", "TEXT NOT NULL DEFAULT ''"},
	{"log_max_age", "INTEGER NOT NULL DEFAULT 0"},
	{"log_max_entries", "INTEGER NOT NULL DEFAULT 0"},
	// Cached trash stats, refreshed by a scan alongside file_count and
	// total_size, and by the server after any delete or trash change. Measured rather than derived: the trash is deliberately not
	// indexed, so its size can only come from walking it, which is exactly why
	// it is cached here instead of computed per request or per scrape.
	{"trash_bytes", "INTEGER NOT NULL DEFAULT 0"},
	{"trash_files", "INTEGER NOT NULL DEFAULT 0"},
	{"trash_measured", "INTEGER NOT NULL DEFAULT 0"},
	{"usage_stats", "TEXT NOT NULL DEFAULT ''"},
	{"folder_browsing", "TEXT NOT NULL DEFAULT ''"},
	// '' = use the global backfill_date_from_mtime default; 'always'/'never'
	// override it for this library. See dateset.ShouldBackfill.
	{"backfill_date", "TEXT NOT NULL DEFAULT ''"},
	// Video thumbnail seek offset, seconds. 0 = the built-in default (5s).
	// See config.Library.ThumbSeekSeconds.
	{"thumb_time", "REAL NOT NULL DEFAULT 0"},
	// Opt-in scan-time embedded-thumbnail write. Off by default. See
	// internal/thumbembed.
	{"embed_default_thumbnail", "INTEGER NOT NULL DEFAULT 0"},
	// Upload placement policy. Empty means "structure", which renders the
	// structure template and falls back to the inbox for a file whose
	// metadata cannot fill it, so an existing library upgrades into the
	// behavior its owner would expect without a backfill.
	{"upload_placement", "TEXT NOT NULL DEFAULT ''"},
	{"inbox_path", "TEXT NOT NULL DEFAULT ''"},
	// Cached staging/temp stats, refreshed by temp_sweep — same reasoning as
	// the trash columns above: neither directory is indexed, so their size
	// can only come from a walk, and temp_sweep already walks the library.
	{"staging_bytes", "INTEGER NOT NULL DEFAULT 0"},
	{"staging_files", "INTEGER NOT NULL DEFAULT 0"},
	{"staging_measured", "INTEGER NOT NULL DEFAULT 0"},
	{"temp_bytes", "INTEGER NOT NULL DEFAULT 0"},
	{"temp_files", "INTEGER NOT NULL DEFAULT 0"},
	{"temp_measured", "INTEGER NOT NULL DEFAULT 0"},
	// Hover preview settings. hover_preview defaults ON (1, unlike every
	// other bool column here) so an existing library upgrades into the
	// same default a newly created one gets — no split-brain where old and
	// new libraries disagree. The other three are 0 = built-in default,
	// same convention as thumb_time. See config.Library.HoverPreviewEnabled.
	{"hover_preview", "INTEGER NOT NULL DEFAULT 1"},
	{"hover_preview_frames", "INTEGER NOT NULL DEFAULT 0"},
	{"hover_preview_width", "INTEGER NOT NULL DEFAULT 0"},
	{"hover_preview_interval_ms", "INTEGER NOT NULL DEFAULT 0"},
	// Chapter thumbnails: on, 2 seconds into the chapter. The offset's
	// default is the real value and not 0 = built-in, because 0 means the
	// chapter's first frame. Matches config.DefaultChapterThumbnailOffset.
	{"chapter_thumbnails", "INTEGER NOT NULL DEFAULT 1"},
	{"chapter_thumbnail_offset", "INTEGER NOT NULL DEFAULT 2"},
}

// lateDailyColumns are library_daily columns added after the table shipped.
// Counters, so a zero default is the honest value for days that predate
// them — not a backfill, because nothing recorded what was uploaded before
// anything counted it.
var lateDailyColumns = []struct{ name, def string }{
	{"bytes_recv", "INTEGER NOT NULL DEFAULT 0"},
	{"uploads", "INTEGER NOT NULL DEFAULT 0"},
}

// lateCollectionColumns are collections columns that reached the schema
// after the table did, upgraded exactly like lateLibraryColumns.
//
// Both carry the shape an existing static collection already had, so an
// upgraded row needs no backfill: membership defaults to 'static', which
// is what every collection written before saved searches existed is.
var lateCollectionColumns = []struct{ name, def string }{
	{"membership", "TEXT NOT NULL DEFAULT 'static'"},
	{"query", "TEXT NOT NULL DEFAULT ''"},
	// '' = no sync bitrate cap, which is what every collection written
	// before this existed already behaves as.
	{"sync_max_bitrate", "TEXT NOT NULL DEFAULT ''"},
	// '' = "transcode", the on-by-default policy for a device sync
	// converting a file its platform cannot decode. An upgraded collection
	// gets the new default rather than "original" (today's behaviour)
	// because the maintainer chose on-by-default, safe only once stage 1
	// (sync respects cellular) shipped — see the tracker item.
	{"sync_transcode_video", "TEXT NOT NULL DEFAULT ''"},
	// '' = fall back to the type default, which is what every collection
	// written before this existed already behaves as.
	{"default_view", "TEXT NOT NULL DEFAULT ''"},
	// '' = fall back to the per-type default column set, which is what
	// every collection written before this existed already behaves as.
	{"columns", "TEXT NOT NULL DEFAULT ''"},
	// 0 = volume leveling on, for the audio collections that already existed
	// too: the maintainer chose on by default (TC-0266).
	{"volume_leveling_off", "INTEGER NOT NULL DEFAULT 0"},
	// Beside the column above rather than replacing it, so every collection
	// keeps its setting with no backfill.
	{"volume_leveling_stronger", "INTEGER NOT NULL DEFAULT 0"},
}

// lateUserColumns are users columns that reached the schema after the
// table did. language's empty default is Auto, which is what every account
// meant before the column existed.
var lateUserColumns = []struct{ name, def string }{
	{"language", "TEXT NOT NULL DEFAULT ''"},
	{"last_login", "INTEGER NOT NULL DEFAULT 0"},
	{"last_seen", "INTEGER NOT NULL DEFAULT 0"},
}

// lateSessionColumns are sessions columns that reached the schema after the
// table did.
var lateSessionColumns = []struct{ name, def string }{
	{"public_id", "TEXT NOT NULL DEFAULT ''"},
	{"last_seen", "INTEGER NOT NULL DEFAULT 0"},
	{"user_agent", "TEXT NOT NULL DEFAULT ''"},
	{"ip", "TEXT NOT NULL DEFAULT ''"},
}

// lateUploadColumns are upload_sessions columns that reached the schema
// after the table did, upgraded exactly like lateLibraryColumns.
//
// The table is a 24-hour scratchpad, so dropping and recreating it would
// also have worked — but a session row is the only record that a client has
// sent 3 GB of a 4 GB video, and destroying that on an upgrade is the one
// thing the table exists to prevent.
var lateUploadColumns = []struct{ name, def string }{
	{"dest_dir", "TEXT NOT NULL DEFAULT ''"},
}

// lateEncodingProfileColumns are encoding_profiles columns that reached
// the schema after the table did. codec's empty default resolves to
// encodeprofile.DefaultCodec (h265), which is exactly what every profile
// written before this column existed already produced — an upgraded row
// needs no backfill to keep encoding the same way it always did. crf's
// default of 28 is never actually left in place on an existing row: it
// exists only so the ALTER itself succeeds against NOT NULL, and
// reconcileEncodingProfiles immediately overwrites it via
// migrateEncodingProfileQualityToCRF in the same reconcile pass.
var lateEncodingProfileColumns = []struct{ name, def string }{
	{"codec", "TEXT NOT NULL DEFAULT ''"},
	{"crf", "INTEGER NOT NULL DEFAULT 28"},
}

// NewID returns a fresh opaque 24-hex-character id (ObjectID-shaped, so
// existing URL patterns and thumbnail-cache keys stay valid).
func NewID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("db.NewID: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// IsUniqueViolation reports whether err is a SQLite UNIQUE-constraint
// failure (the replacement for mongo.IsDuplicateKeyError).
func IsUniqueViolation(err error) bool {
	var se *sqlite.Error
	if errors.As(err, &se) {
		code := se.Code()
		return code == sqlitelib.SQLITE_CONSTRAINT_UNIQUE ||
			code == sqlitelib.SQLITE_CONSTRAINT_PRIMARYKEY
	}
	return false
}
