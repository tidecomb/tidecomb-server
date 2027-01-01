package db

import "strings"

// The schema has two halves with different lifecycles.
//
// The scan-derived index is files + files_fts: each media file is a JSON
// document in files.doc, the fields the app filters/sorts/indexes on are
// VIRTUAL generated columns over that JSON (adding a new metadata field
// needs no DDL — it just appears in the document), and files_fts is an
// external-content FTS5 index kept in sync by triggers. Its *content* is
// derived and can be rebuilt from a rescan; its *identity* (files.id)
// cannot, because collections reference those ids. So a schemaVersion bump
// reshapes the table in place, carrying id and doc across — see
// reshapeDerived in db.go.
//
// controlPlaneSchemaSQL holds the authoritative state that is NOT derived
// from a scan — library definitions, user accounts, and sessions. These
// tables have fixed shapes, use plain typed columns, and are ensured with
// CREATE TABLE IF NOT EXISTS so a schemaVersion bump never destroys them.

// filesTable renders the files-table DDL under the given name.
func filesTable(name string) string {
	return strings.ReplaceAll(filesTableSQL, "{{table}}", name)
}

// derivedSchemaSQL creates the whole derived index from scratch, for a
// database that has none.
func derivedSchemaSQL() string {
	return filesTable("files") + filesIndexSQL + ftsSchemaSQL + keywordsSchemaSQL
}

// filesTableSQL is the files-table DDL with the table name left as
// {{table}}. reshapeDerived builds the new shape under a scratch name and
// swaps it in, so the name has to be substitutable; every other user wants
// "files" and goes through filesTable.
const filesTableSQL = `
CREATE TABLE {{table}} (
  id   TEXT PRIMARY KEY,
  doc  TEXT NOT NULL,
  library        TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.library')) VIRTUAL,
  path           TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.path')) VIRTUAL,
  type           TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.type')) VIRTUAL,
  size           INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.size')) VIRTUAL,
  mtime          INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.mtime')) VIRTUAL,
  last_seen      INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.last_seen')) VIRTUAL,
  -- meta_mtime/meta_size are the "witness": the mtime and size the file had
  -- when its metadata was last extracted. PendingFiles re-extracts whenever
  -- either has drifted from the current stat, so an external edit that
  -- preserves mtime is still caught by the size change.
  meta_mtime     INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.meta_mtime')) VIRTUAL,
  meta_size      INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.meta_size')) VIRTUAL,
  title          TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.title')) VIRTUAL,
  artist         TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.artist')) VIRTUAL,
  album          TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.album')) VIRTUAL,
  album_artist   TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.album_artist')) VIRTUAL,
  genre          TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.genre')) VIRTUAL,
  comment        TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.comment')) VIRTUAL,
  date           TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.date')) VIRTUAL,
  catalog_number TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.catalog_number')) VIRTUAL,
  rating         INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.rating')) VIRTUAL,
  -- keywords is a JSON array; json_extract returns its text form
  -- (["game","screenshot"]) and the FTS tokenizer splits that into the
  -- keyword words, folding keywords into full-text search. Exact keyword
  -- matching does not use this column — it uses the file_keywords index.
  keywords_text  TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.keywords')) VIRTUAL,
  -- csig is the bounded head+tail content signature (internal/scan/csig.go).
  -- Promoted to a generated column so exact-duplicate grouping and the
  -- upload dedupe probe are index-backed rather than a full-table
  -- json_extract scan. See lateDerivedIndexSQL for the index itself.
  csig           TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.csig')) VIRTUAL,
  -- The capture coordinates, pulled out of the GeoJSON point in doc.gps.
  -- Promoted for the same reason csig was: a bounding box was a full scan
  -- with three json_extract per row -- 42.8 ms over 50k files, the most
  -- expensive predicate shape the system had -- and grouping points for the
  -- map made that worse, not better. See lateDerivedIndexSQL for the index.
  --
  -- GeoJSON orders a point [lon, lat], so coordinates[0] is LONGITUDE and
  -- coordinates[1] is LATITUDE. Swapping them yields a perfectly functional
  -- index over silently transposed coordinates.
  gps_lat        REAL    GENERATED ALWAYS AS (json_extract(doc,'$.gps.coordinates[1]')) VIRTUAL,
  gps_lon        REAL    GENERATED ALWAYS AS (json_extract(doc,'$.gps.coordinates[0]')) VIRTUAL,
  -- has_chapters/has_subtitles are presence-only facts — whether a file
  -- carries any chapter marks or subtitle tracks at all, never their
  -- content. chapterDocs/subtitleDocs (internal/scan/metadata.go) only
  -- ever set the underlying doc field when it is non-empty, so IS NOT
  -- NULL is a clean check with no empty-array case to guard against.
  -- Subtitles can live under either doc.video or doc.audio (.m4a/.m4b
  -- carry transcripts too), so has_subtitles checks both.
  has_chapters   INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.video.chapters') IS NOT NULL) VIRTUAL,
  has_subtitles  INTEGER GENERATED ALWAYS AS (
    json_extract(doc,'$.video.subtitles') IS NOT NULL
    OR json_extract(doc,'$.audio.subtitles') IS NOT NULL
  ) VIRTUAL,
  -- Whether the file carries a real embedded thumbnail/cover-art stream
  -- at all (video.cover_stream, audio.has_cover) — never what it looks
  -- like. Same presence-only reasoning as has_chapters/has_subtitles.
  has_cover      INTEGER GENERATED ALWAYS AS (
    json_extract(doc,'$.video.cover_stream') IS NOT NULL
    OR json_extract(doc,'$.audio.has_cover') IS NOT NULL
  ) VIRTUAL,
  -- sort_date is what sort=date orders by (internal/search): the date tag
  -- padded to a full date, else the file's modified time, so a file with no
  -- date tag takes its place in the timeline instead of sinking to the end.
  -- See sortDateSQL for the rules and why a missing date is the only fallback.
  sort_date      TEXT    GENERATED ALWAYS AS (` + sortDateSQL + `) VIRTUAL,
  UNIQUE(library, path)
);
`

// sortDateSQL is the expression behind the sort_date generated column
// (TC-0142). It is written against doc, not against the date and mtime
// columns, so it does not depend on one generated column reading another.
//
//   - A date tag counts as present whatever its precision. A year pads to
//     January 1st and a year and month to the 1st, so a year-only album sorts
//     with its year; the full value is kept otherwise, so two files from one
//     day still order by time of day.
//   - Only a missing (or empty) tag falls back to the file's modified time,
//     (an unset 0 counts as missing) rendered in dateset.Layout so the two
//     forms compare as text. A file
//     that has any date therefore does not move when it is edited: its mtime
//     advances and its sort_date does not.
//   - A file with neither is NULL and sorts last, as before.
//
// Must stay identical in filesTableSQL and lateDerivedColumns (db.go).
const sortDateSQL = `COALESCE(
    CASE
      WHEN NULLIF(json_extract(doc,'$.date'),'') IS NULL THEN NULL
      WHEN length(json_extract(doc,'$.date')) = 4 THEN json_extract(doc,'$.date') || '-01-01'
      WHEN length(json_extract(doc,'$.date')) = 7 THEN json_extract(doc,'$.date') || '-01'
      ELSE json_extract(doc,'$.date')
    END,
    strftime('%Y-%m-%d %H:%M:%S', NULLIF(json_extract(doc,'$.mtime'),0), 'unixepoch')
  )`

// filesIndexSQL indexes the files table. Separate from the table DDL
// because a reshape creates the indexes only after the new table has been
// renamed into place (the old table's identically-named indexes go away
// with it).
const filesIndexSQL = `
CREATE INDEX idx_files_lib_genre    ON files(library, genre);
CREATE INDEX idx_files_lib_album    ON files(library, album);
CREATE INDEX idx_files_lib_rating   ON files(library, rating);
CREATE INDEX idx_files_lib_lastseen ON files(library, last_seen);
`

// lateDerivedIndexSQL indexes generated columns that were added after the
// schema was first stamped.
//
// Kept apart from filesIndexSQL, and written IF NOT EXISTS, because of a
// trap the column convention does not cover. lateDerivedColumns repairs an
// existing table with an ALTER, but filesIndexSQL runs only when the files
// table is created or reshaped — so a database that predates a new column
// would get the column and never the index, and the query it was added for
// would be fast on a fresh database and a full scan on the one that
// actually holds the user's library. Running this on every open covers the
// created, reshaped and repaired cases uniformly, which is why a new
// index on a generated column belongs here rather than in both places.
//
// ⚠️ idx_files_gps and idx_files_no_gps are not redundant, and the second is
// not an oversight corrected late — it answers the opposite question and the
// first physically cannot. SQLite may use a partial index only when the
// query's WHERE implies the index's own predicate, so an index built WHERE
// gps_lat IS NOT NULL can never serve a query asking IS NULL. Promoting the
// coordinates to generated columns in 2026-08-25 therefore accelerated the
// bounding box and left "which files still have no location?" a full scan,
// evaluating a json_extract per row because the columns are VIRTUAL. That
// query is how the geo-fill feature finds its work, so it stopped being
// hypothetical. Measured, at half the corpus un-geotagged: 63.3 ms -> 3.8 ms
// at 100k files, 657 ms -> 38.8 ms at 1M (BenchmarkMissingGPS in geo_test.go).
//
// It is keyed on library because that is how the question is always asked,
// and its size is proportional to the un-geotagged rows — so it is small in a
// well-tagged library and shrinks as the feature is used, which is a pleasant
// property for an index whose whole job is finding work still to do.
const lateDerivedIndexSQL = `
CREATE INDEX IF NOT EXISTS idx_files_lib_size ON files(library, size);
CREATE INDEX IF NOT EXISTS idx_files_csig ON files(csig) WHERE csig IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_files_gps ON files(gps_lat, gps_lon) WHERE gps_lat IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_files_no_gps ON files(library) WHERE gps_lat IS NULL;
-- Library-scoped and partial on the "has" side only, like idx_files_gps
-- rather than idx_files_no_gps: there is no "find files still missing
-- this so I can add it" workflow driving demand for the inverse the way
-- geo-fill drives idx_files_no_gps, so no inverse index is built.
CREATE INDEX IF NOT EXISTS idx_files_has_chapters  ON files(library, has_chapters)  WHERE has_chapters = 1;
CREATE INDEX IF NOT EXISTS idx_files_has_subtitles ON files(library, has_subtitles) WHERE has_subtitles = 1;
-- Unlike has_chapters/has_subtitles, has_cover *is* driven by a "find
-- files still missing this" workflow — the needs-thumbnail filter chip,
-- the whole reason this column exists — so it follows idx_files_no_gps's
-- shape (library-scoped, partial on the missing side) rather than
-- idx_files_has_chapters's.
CREATE INDEX IF NOT EXISTS idx_files_no_cover ON files(library) WHERE has_cover = 0;
-- The date sort (sort_date, then mtime), newest first, across all libraries:
-- the home screen's "newest" list. Measured over 100k synthetic audio files:
-- 169 ms without, 0.9 ms with; a 5000-row update cost 204 ms without and
-- 213 ms with; it is about 3 MB and builds in about 0.25 s. DESC because
-- SQLite sorts NULL first, so DESC is the direction that matches "NULLS
-- LAST"; an ascending date sort cannot use it and sorts the rows, exactly as
-- the mtime sort does today.
--
-- The same sort scoped to one library, which is the query every library opens
-- with (TC-0142): 98 ms -> 3.7 ms over 100k files in a library holding a
-- third of them.
--
-- ⚠️ idx_files_lib_sortdate is only safe because Open runs ANALYZE when it
-- creates it (ensureSortIndexStats) and the scheduler runs it daily
-- (JobAnalyze). It ties with idx_files_no_gps on "library = ? AND gps_lat IS
-- NULL": both match the equality, and with no statistics SQLite takes the index
-- created later. On an upgraded database that is always the new one, so the
-- "needs location" filter would fall back to a library-sized scan (3.8 ms became
-- about 63 ms at 100k) while a fresh database kept the fast plan, the exact
-- fresh-versus-upgraded split this block exists to prevent.
-- TestOpenUpgradesGeoColumnsAndIndex caught it. Measured: PRAGMA optimize does
-- not break the tie; a full ANALYZE does (and keeps the genre, rating and
-- date-sort plans right), at 159 ms per 100k files. Do not drop the ANALYZE, and
-- do not add another (library, ...) index without re-checking that test.
CREATE INDEX IF NOT EXISTS idx_files_lib_sortdate ON files(library, sort_date DESC, mtime DESC);
CREATE INDEX IF NOT EXISTS idx_files_sortdate ON files(sort_date DESC, mtime DESC);
`

// ftsSchemaSQL is the FTS5 index over files plus the triggers that keep it
// in sync. It is external-content (content='files'), so it is torn down
// and rebuilt whenever the files table underneath it is replaced.
const ftsSchemaSQL = `
CREATE VIRTUAL TABLE files_fts USING fts5(
  title, artist, album, album_artist, genre, comment, date, catalog_number, path, keywords_text,
  content='files', content_rowid='rowid', tokenize='porter unicode61'
);

CREATE TRIGGER files_ai AFTER INSERT ON files BEGIN
  INSERT INTO files_fts(rowid, title, artist, album, album_artist, genre, comment, date, catalog_number, path, keywords_text)
  VALUES (new.rowid, new.title, new.artist, new.album, new.album_artist, new.genre, new.comment, new.date, new.catalog_number, new.path, new.keywords_text);
END;
CREATE TRIGGER files_ad AFTER DELETE ON files BEGIN
  INSERT INTO files_fts(files_fts, rowid, title, artist, album, album_artist, genre, comment, date, catalog_number, path, keywords_text)
  VALUES ('delete', old.rowid, old.title, old.artist, old.album, old.album_artist, old.genre, old.comment, old.date, old.catalog_number, old.path, old.keywords_text);
END;
CREATE TRIGGER files_au AFTER UPDATE ON files BEGIN
  INSERT INTO files_fts(files_fts, rowid, title, artist, album, album_artist, genre, comment, date, catalog_number, path, keywords_text)
  VALUES ('delete', old.rowid, old.title, old.artist, old.album, old.album_artist, old.genre, old.comment, old.date, old.catalog_number, old.path, old.keywords_text);
  INSERT INTO files_fts(rowid, title, artist, album, album_artist, genre, comment, date, catalog_number, path, keywords_text)
  VALUES (new.rowid, new.title, new.artist, new.album, new.album_artist, new.genre, new.comment, new.date, new.catalog_number, new.path, new.keywords_text);
END;
`

// keywordsSchemaSQL is the exact keyword index: a derived junction table,
// one row per (file, keyword), kept in sync with doc.keywords by triggers
// on files (the same pattern files_fts uses). It gives strict,
// case-insensitive (values are normalized on write), index-backed keyword
// lookups that scale — unlike a json_each scan over every document. Like
// files_fts it is torn down and rebuilt whenever the files table beneath it
// is replaced (see derivedDropAuxSQL and reshapeDerived).
const keywordsSchemaSQL = `
CREATE TABLE file_keywords (
  file_id TEXT NOT NULL,
  keyword TEXT NOT NULL,
  PRIMARY KEY (file_id, keyword)
) WITHOUT ROWID;
CREATE INDEX idx_file_keywords_kw ON file_keywords(keyword, file_id);

CREATE TRIGGER files_kw_ai AFTER INSERT ON files BEGIN
  INSERT INTO file_keywords(file_id, keyword)
    SELECT new.id, value FROM json_each(new.doc, '$.keywords');
END;
CREATE TRIGGER files_kw_ad AFTER DELETE ON files BEGIN
  DELETE FROM file_keywords WHERE file_id = old.id;
END;
CREATE TRIGGER files_kw_au AFTER UPDATE ON files BEGIN
  DELETE FROM file_keywords WHERE file_id = old.id;
  INSERT INTO file_keywords(file_id, keyword)
    SELECT new.id, value FROM json_each(new.doc, '$.keywords');
END;
`

const controlPlaneSchemaSQL = `
CREATE TABLE IF NOT EXISTS libraries (
  id         TEXT PRIMARY KEY,
  name       TEXT NOT NULL,
  path       TEXT NOT NULL DEFAULT '',
  type       TEXT NOT NULL DEFAULT '',
  structure  TEXT NOT NULL DEFAULT '',
  -- Where an upload lands in this library: '' / 'structure' renders the
  -- structure template and falls back to the inbox when a file's metadata
  -- cannot fill it, 'inbox' always uses the inbox. See config.InboxDir.
  upload_placement TEXT NOT NULL DEFAULT '',
  inbox_path       TEXT NOT NULL DEFAULT '',  -- '' = 'Inbox'
  columns    TEXT NOT NULL DEFAULT '',
  default_view TEXT NOT NULL DEFAULT '',
  default_sort TEXT NOT NULL DEFAULT '',      -- '' = server default order (library, path)
  default_sort_dir TEXT NOT NULL DEFAULT '',  -- '' = asc; asc|desc
  convert_quality TEXT NOT NULL DEFAULT '',
  diagnostics TEXT NOT NULL DEFAULT '',
  scan_schedule   TEXT NOT NULL DEFAULT '',    -- '' = weekly; off|daily|weekly
  log_schedule    TEXT NOT NULL DEFAULT '',    -- '' = weekly; off|daily|weekly|monthly
  log_max_age     INTEGER NOT NULL DEFAULT 0,  -- days;    0 = the built-in default
  log_max_entries INTEGER NOT NULL DEFAULT 0,  -- entries; 0 = the built-in default
  -- Cached trash stats, refreshed by a scan alongside file_count/total_size
  -- and by the server after any delete or trash change.
  -- The trash is deliberately never indexed, so these can only come from a
  -- walk; caching them is what lets "which library needs emptying" be answered
  -- without walking every library on a page load or a scrape.
  trash_bytes     INTEGER NOT NULL DEFAULT 0,
  trash_files     INTEGER NOT NULL DEFAULT 0,
  trash_measured  INTEGER NOT NULL DEFAULT 0,  -- unix seconds; 0 = never measured
  -- Cached staging/temp stats, refreshed by temp_sweep. Same reasoning as
  -- trash: .tc-staging and remux temps are deliberately unindexed, so their
  -- size can only come from a walk, and temp_sweep already walks the
  -- library on a schedule.
  staging_bytes    INTEGER NOT NULL DEFAULT 0,
  staging_files    INTEGER NOT NULL DEFAULT 0,
  staging_measured INTEGER NOT NULL DEFAULT 0,
  temp_bytes       INTEGER NOT NULL DEFAULT 0,
  temp_files       INTEGER NOT NULL DEFAULT 0,
  temp_measured    INTEGER NOT NULL DEFAULT 0,
  usage_stats     TEXT NOT NULL DEFAULT '',    -- '' = keep daily totals, 'off' = none
  folder_browsing TEXT NOT NULL DEFAULT '',    -- '' = browsable, 'off' = hide the folder tree
  -- Per-library override of the backfill_date_from_mtime setting. '' = use
  -- the global default, 'always'/'never' force it on/off for this library
  -- regardless of the global setting. See dateset.ShouldBackfill for why
  -- this is resolved per file kind rather than per library type.
  backfill_date TEXT NOT NULL DEFAULT '',
  thumb_time REAL NOT NULL DEFAULT 0,          -- seconds; 0 = the built-in default (5s)
  -- Opt-in scan-time write: a video with no embedded cover gets one at
  -- thumb_time, written into the file itself. Off (0) by default -- a
  -- scan must never rewrite a user's media file without this being
  -- turned on. See internal/thumbembed.
  embed_default_thumbnail INTEGER NOT NULL DEFAULT 0,
  -- Hover preview: a short slideshow of sampled frames on grid hover
  -- (mouse) or long-press (iPad/iPhone). hover_preview defaults ON (1) so
  -- video/mixed libraries get it without discovering a settings page; the
  -- resolver forces it off for photo/audio regardless of this value. The
  -- other three follow the "0 = built-in default" convention thumb_time
  -- above already uses. See config.Library.HoverPreviewEnabled and siblings.
  hover_preview INTEGER NOT NULL DEFAULT 1,
  hover_preview_frames INTEGER NOT NULL DEFAULT 0,      -- 0 = built-in 5; else 2..10
  hover_preview_width INTEGER NOT NULL DEFAULT 0,       -- 0 = built-in 320; else 160/320/480/640
  hover_preview_interval_ms INTEGER NOT NULL DEFAULT 0, -- 0 = built-in 600; else 200..5000
  -- Chapter thumbnails: on by default, forced off for photo/audio in API
  -- responses. See config.Library.ChapterThumbnailsEnabled.
  chapter_thumbnails INTEGER NOT NULL DEFAULT 1,
  chapter_thumbnail_offset INTEGER NOT NULL DEFAULT 2,  -- seconds, 0..60; 0 is a real value, not "built-in"
  file_count INTEGER NOT NULL DEFAULT 0,
  total_size INTEGER NOT NULL DEFAULT 0,
  last_scan  INTEGER
);

CREATE TABLE IF NOT EXISTS users (
  id            TEXT PRIMARY KEY,
  username      TEXT NOT NULL UNIQUE,
  password_hash BLOB NOT NULL,
  admin         INTEGER NOT NULL DEFAULT 0,
  roles         TEXT NOT NULL DEFAULT '{}',
  created_at    INTEGER NOT NULL,
  language      TEXT NOT NULL DEFAULT '', -- interface language, '' = Auto (TC-0220)
  last_login    INTEGER NOT NULL DEFAULT 0,
  last_seen     INTEGER NOT NULL DEFAULT 0  -- coalesced in memory, see lastseen.go
);

CREATE TABLE IF NOT EXISTS sessions (
  id          TEXT PRIMARY KEY,
  user_id     TEXT NOT NULL DEFAULT '',
  impersonate TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL,
  expires_at  INTEGER NOT NULL,           -- pushed out while used (user sessions)
  public_id   TEXT NOT NULL DEFAULT '',   -- names the row in the admin listing; id is the secret
  last_seen   INTEGER NOT NULL DEFAULT 0,
  user_agent  TEXT NOT NULL DEFAULT '',
  ip          TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_exp  ON sessions(expires_at);

-- Per-device credentials. A phone backing up in the background cannot be
-- served by either existing credential: the tidecomb_session cookie belongs to
-- a person's sign-in and carries their full access, and the static --token authenticates as global admin
-- over every library. Neither is right for a request the OS replays hours
-- after the app was suspended.
--
-- Authorization is DERIVED from the owning user's roles and then narrowed,
-- never widened: admin is always false, and scope bounds which routes the
-- credential reaches at all. It invents no new authorization concept.
CREATE TABLE IF NOT EXISTS device_tokens (
  id         TEXT PRIMARY KEY,           -- the public half of tcd_<id>_<secret>
  user_id    TEXT NOT NULL,              -- owner; roles are read from them at each request
  name       TEXT NOT NULL DEFAULT '',   -- what the user called this device
  hash       BLOB NOT NULL,              -- bcrypt of the secret half; the secret is shown once
  library    TEXT NOT NULL DEFAULT '',   -- '' = every library the owner can reach
  scope      TEXT NOT NULL DEFAULT '',   -- 'ingest' = upload only, and nothing else
  created_at INTEGER NOT NULL DEFAULT 0,
  last_used  INTEGER NOT NULL DEFAULT 0, -- coalesced in memory, flushed by session_sweep
  expires_at INTEGER NOT NULL DEFAULT 0, -- 0 = never; swept alongside sessions
  idle_expiry INTEGER NOT NULL DEFAULT 0 -- 1 = expires_at moves while the token is used
);
CREATE INDEX IF NOT EXISTS idx_devtokens_user ON device_tokens(user_id);
CREATE INDEX IF NOT EXISTS idx_devtokens_exp  ON device_tokens(expires_at);

CREATE TABLE IF NOT EXISTS collections (
  id          TEXT PRIMARY KEY,
  owner_id    TEXT NOT NULL,
  name        TEXT NOT NULL,
  type        TEXT NOT NULL,              -- kinds accepted: 'video'|'photo'|'audio'|'mixed'
  -- How membership is determined. 'static' reads collection_items (a
  -- curated file list); 'dynamic' re-runs the query column on every read,
  -- so a saved search gains and loses files as the metadata changes. NOT
  -- the same axis as the type column, which names the kinds accepted
  -- either way.
  membership  TEXT NOT NULL DEFAULT 'static', -- 'static' | 'dynamic'
  -- The saved search, as JSON in the same wire vocabulary the URL and the
  -- REST API use ({"min_rating":"5","kind":"photo"}). Empty for static.
  query       TEXT NOT NULL DEFAULT '',
  ordered     INTEGER NOT NULL DEFAULT 0, -- plays/reads in position order (static only)
  description TEXT NOT NULL DEFAULT '',
  -- Maximum audio bitrate a device sync downsizes this collection's files
  -- to, in ffmpeg -b:a form: '96k'|'128k'|'160k'|'192k'. Empty means no cap
  -- (sync at the source bitrate) -- the DEFAULT '' convention this file
  -- follows throughout, so upgrading never changes a collection's synced
  -- size. Audio collections only (see collections.go's syncMaxBitrate); a
  -- source already at or below the cap is never re-encoded upward.
  sync_max_bitrate TEXT NOT NULL DEFAULT '',
  -- A device sync's policy for a file its platform cannot decode:
  -- 'transcode' (also what '' means -- on by default), 'skip' (leave it off
  -- the device), 'original' (today's behaviour -- download it unplayable).
  -- Video and mixed collections only (see collections.go's
  -- syncTranscodeVideo); the per-file decision is the requesting client's.
  sync_transcode_video TEXT NOT NULL DEFAULT '',
  -- Layout the dashboard opens this collection in: 'list'|'table'|'grid'.
  -- Empty falls back to the type default, exactly as libraries.default_view
  -- already works (see config.DefaultViewFor). Validated against
  -- config.ValidViews for the collection's type (collections.go's
  -- defaultView).
  default_view TEXT NOT NULL DEFAULT '',
  -- Ordered list-view column selection, JSON-encoded exactly as
  -- libraries.columns is. Empty means "use the per-type default"
  -- (config.DefaultColumns) -- validated against config.ValidColumnKeys
  -- for the collection's type (collections.go's columns).
  columns TEXT NOT NULL DEFAULT '',
  -- 1 = clients do not raise this collection's quiet songs. Stored as the
  -- exception because leveling is on by default, existing collections
  -- included. Audio collections only; see Collection.Leveling.
  volume_leveling_off INTEGER NOT NULL DEFAULT 0,
  -- 1 = the level is "stronger" rather than "normal". Means nothing while
  -- volume_leveling_off is 1.
  volume_leveling_stronger INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  UNIQUE(owner_id, name)                  -- names unique PER OWNER, never global
);
CREATE INDEX IF NOT EXISTS idx_collections_owner ON collections(owner_id);

-- Per-user access grants (sharing). The owner is implicit, never listed here.
CREATE TABLE IF NOT EXISTS collection_grants (
  collection_id TEXT NOT NULL,
  user_id       TEXT NOT NULL,
  role          TEXT NOT NULL,   -- 'admin' (edit) | 'viewer' (read-only)
  PRIMARY KEY (collection_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_collgrants_user ON collection_grants(user_id);

-- Membership. file_id references files.id BY VALUE with deliberately no FK.
-- The original reason (the files table was dropped and recreated on a
-- schema bump) no longer holds — reshapeDerived now carries ids across —
-- but the reference stays soft on purpose: a scan purges rows for files
-- that vanished from disk, and an FK would either block that purge or
-- cascade into a user's curated collection. Membership is authoritative
-- state and a scan must not silently edit it, so missing files are skipped
-- when items are resolved instead.
CREATE TABLE IF NOT EXISTS collection_items (
  collection_id TEXT NOT NULL,
  file_id       TEXT NOT NULL,
  position      INTEGER NOT NULL DEFAULT 0,
  added_at      INTEGER NOT NULL,
  PRIMARY KEY (collection_id, file_id)
);
CREATE INDEX IF NOT EXISTS idx_collitems_coll ON collection_items(collection_id, position);

-- How each user arranges their own collections list: groups, order, and what
-- is hidden (TC-0230). Per user and never a column on collections, because a
-- shared collection sits somewhere different in everyone's list. No rows
-- means sorted by name. id is a collection's id or a group's own; parent_id
-- allows nesting, which the server refuses for now (one level of groups).
CREATE TABLE IF NOT EXISTS collection_layout (
  user_id   TEXT NOT NULL,
  id        TEXT NOT NULL,
  parent_id TEXT NOT NULL DEFAULT '',   -- '' = top level
  kind      TEXT NOT NULL,              -- 'group' | 'collection'
  name      TEXT NOT NULL DEFAULT '',   -- groups only
  position  INTEGER NOT NULL,
  hidden    INTEGER NOT NULL DEFAULT 0,
  collapsed INTEGER NOT NULL DEFAULT 0, -- groups only
  PRIMARY KEY (user_id, id)
);

-- Per-library diagnostics: what a scan could not do, and why. A scan used to
-- report only a count of failures, which told a user nothing they could act
-- on; these rows carry the tool's own error text and the file it was about.
--
-- Derived-ish but deliberately control-plane: a rescan regenerates the
-- extract_failed rows, but the history of *past* scans is not reproducible
-- from the files on disk, and losing it on a schema bump would defeat the
-- point. Retention is bounded (ApplyEventRetention; condition events such as
-- media_incomplete are exempt, one row per file at most), and writing is per-library
-- opt-out via libraries.diagnostics.
--
-- file_id references files.id by value with no FK, for the same reason as
-- collection_items above: a purge must not be blocked by, or cascade into,
-- this table. A file that goes away just leaves a row whose link 404s.
CREATE TABLE IF NOT EXISTS library_events (
  id      INTEGER PRIMARY KEY,
  library TEXT NOT NULL,
  ts      INTEGER NOT NULL,          -- unix seconds
  level   TEXT NOT NULL,             -- 'warn' | 'error'
  event   TEXT NOT NULL,             -- an Event* name from events.go
  file_id TEXT NOT NULL DEFAULT '',  -- '' for library-level events
  path    TEXT NOT NULL DEFAULT '',  -- library-relative
  detail  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_libevents_lib ON library_events(library, ts DESC, id DESC);

-- When each recurring maintenance job last ran. This is *run state*, not
-- schedule configuration: the schedule itself lives on the libraries row
-- (scan_schedule, log_schedule) beside the rest of that library's config,
-- so one PATCH edits it and one validation path checks it.
--
-- Control-plane, because it is authoritative and unreproducible: nothing on
-- disk records that a sweep happened, and losing these rows makes every job
-- fire again at once. Small — one row per job per scope, never per run.
--
-- Deliberately not a history table. Only the last run is kept, because the
-- only question asked of it is "is this due"; scan outcomes that a user
-- might want to look back on go to library_events instead. scope is the
-- library id, or '' for a server-wide job with no library.
CREATE TABLE IF NOT EXISTS job_runs (
  scope      TEXT NOT NULL,              -- library id, or '' for a server-wide job
  job        TEXT NOT NULL,              -- 'scan'|'log_prune'|'temp_sweep'|'session_sweep'|'thumb_evict'|'upload_sweep'|'history_prune'|'artwork_prune'|'analyze'
  last_run   INTEGER NOT NULL DEFAULT 0, -- unix seconds, when the attempt started
  last_ok    INTEGER NOT NULL DEFAULT 0, -- unix seconds of the last success
  last_error TEXT NOT NULL DEFAULT '',   -- '' when the last run succeeded
  PRIMARY KEY (scope, job)
);

-- job_history: what each finished on-demand job (the Job Queue's seven
-- kinds — scan, convert, install, transcribe, transcribebatch, encode, cut)
-- did, kept for a bounded window so a job that finished before anyone read
-- it is still there to read (TC-0152).
--
-- Control-plane, because nothing on disk records that a batch encode ran,
-- who started it or what it reported, and the server is restarted often
-- enough that an in-memory record is gone before it is read. Append-only
-- and shaped like library_events rather than job_runs: one small
-- denormalized row per finished job, never updated, trimmed by age
-- (history_prune) or by a user's Clear. Deliberately NOT resumable run
-- state — a row is written only once a job has stopped, so there is no
-- "what was in flight at shutdown" question for it to answer.
--
-- library/libraries mirror the live jobView's split (one library, or a
-- JSON array for a batch pass, or neither for an install). No FK, the same
-- omission as library_events, so DeleteLibrary purges by hand. user_id is
-- users.id by value (device_tokens' convention), '' when no account started
-- it: a scheduled scan (origin = 'schedule'), the static token, open mode.
-- summary is per-kind JSON, not a shape shared across kinds.
CREATE TABLE IF NOT EXISTS job_history (
  id          INTEGER PRIMARY KEY,
  job_id      TEXT NOT NULL,              -- the live "<kind>:<scope>" id
  kind        TEXT NOT NULL,
  title       TEXT NOT NULL DEFAULT '',
  state       TEXT NOT NULL,              -- 'completed' | 'failed' | 'cancelled'
  library     TEXT NOT NULL DEFAULT '',
  libraries   TEXT NOT NULL DEFAULT '[]', -- JSON array, batch passes only
  user_id     TEXT NOT NULL DEFAULT '',
  username    TEXT NOT NULL DEFAULT '',   -- as of the run, for display
  origin      TEXT NOT NULL DEFAULT 'user', -- 'user' | 'schedule'
  started_at  INTEGER NOT NULL,           -- unix seconds
  finished_at INTEGER NOT NULL,           -- unix seconds
  done        INTEGER NOT NULL DEFAULT 0,
  total       INTEGER NOT NULL DEFAULT 0,
  failed      INTEGER NOT NULL DEFAULT 0, -- items that failed inside a completed pass
  error       TEXT NOT NULL DEFAULT '',
  summary     TEXT NOT NULL DEFAULT ''    -- per-kind JSON, '' when none
);
CREATE INDEX IF NOT EXISTS idx_jobhistory_finished ON job_history(finished_at DESC, id DESC);

-- job_history_log: a finished job's saved output, beside its job_history
-- row rather than a column on it (TC-0152, "No
-- logs in v1"). Generic, but only encode opts in: a scan or a conversion's
-- output would be unbounded across however many finish per day, which is
-- why v1 kept no logs at all. The first reader is the vidqc quality check,
-- whose report is only useful as the text it prints.
--
-- No FK, matching job_history's own posture. Every path that deletes
-- job_history rows then drops the orphans in one statement
-- (deleteOrphanJobLogs) — so a new delete path must call it too. The text
-- is capped at persist time (internal/server's jobLog.saved), so a row
-- is bounded even when ffmpeg is not.
CREATE TABLE IF NOT EXISTS job_history_log (
  history_id INTEGER PRIMARY KEY,         -- job_history.id, by value
  log        TEXT NOT NULL                -- '' is a saved, empty output
);

-- artwork_lookups: online artwork lookup's results (TC-0228 Revision §5),
-- one row per lookup group (an album group, or a single looked up by artist
-- and title), aggregated across every run and every user into the one
-- "Album art" page. A row holds the group's candidates as JSON (each an
-- artlookup.Candidate: source, catalog id, cover URLs, score, kind, and the
-- album, genre and year it would fill) and the decision state:
-- 'review' (found, nothing applied yet), 'applied' (applied = the index of
-- the candidate written), 'nothing' (the catalogs had nothing) or 'skipped'
-- (a user said no). run is the lookup run that made it, for ?run=.
--
-- Control-plane, because it is authoritative and unreproducible: the
-- candidates cost rate-limited catalog requests, an unanswered decision is
-- the user's, and the server restarts routinely. Each row expires on its
-- own (expires_at = looked_up_at + artwork_lookup_keep_days), and
-- artwork_prune deletes expired rows, rows past the 20,000-file cap (oldest
-- first) and rows whose files are all gone. Rows belong to files, not to a
-- user: anyone who can write the library sees and decides them. A group
-- never spans libraries, so library is the access scope.
CREATE TABLE IF NOT EXISTS artwork_lookups (
  id           INTEGER PRIMARY KEY,
  library      TEXT NOT NULL,
  group_key    TEXT NOT NULL,              -- normalized artist + album (or + title for a single)
  artist       TEXT NOT NULL DEFAULT '',   -- what was looked up, for display
  album        TEXT NOT NULL DEFAULT '',
  title        TEXT NOT NULL DEFAULT '',   -- a single's title
  state        TEXT NOT NULL,              -- 'review' | 'applied' | 'nothing' | 'skipped'
  tier         TEXT NOT NULL DEFAULT '',   -- the auto-apply tier the run used
  candidates   TEXT NOT NULL DEFAULT '[]', -- JSON array of artlookup.Candidate, best first
  applied      INTEGER NOT NULL DEFAULT -1, -- index into candidates; -1 when none
  run          TEXT NOT NULL DEFAULT '',
  looked_up_at INTEGER NOT NULL,           -- unix seconds
  expires_at   INTEGER NOT NULL,           -- unix seconds
  fill         TEXT NOT NULL DEFAULT '',   -- the run's fill choice: '' not recorded, 'none', or a comma list
  error        TEXT NOT NULL DEFAULT ''    -- why the catalogs could not answer (state 'nothing'); the next run asks again
);
CREATE INDEX IF NOT EXISTS idx_artlookups_state ON artwork_lookups(state, library, expires_at);
CREATE INDEX IF NOT EXISTS idx_artlookups_exp   ON artwork_lookups(expires_at);
CREATE INDEX IF NOT EXISTS idx_artlookups_run   ON artwork_lookups(run) WHERE run <> '';

-- artwork_lookup_files: which files a lookup row covers. file_id is the
-- primary key, so a file is in at most one row: a newer lookup of a file
-- takes it out of its old row (and an old row left with no files goes).
-- file_id is files.id by value, the collection_items convention; a row
-- whose files are all gone from the index is hidden at once and pruned.
CREATE TABLE IF NOT EXISTS artwork_lookup_files (
  file_id   TEXT PRIMARY KEY,
  lookup_id INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_artlookupfiles_lookup ON artwork_lookup_files(lookup_id);

-- upload_sessions: one in-flight upload.
--
-- The on-disk half is <library>/.tc-staging/<id><ext> (internal/staging).
-- This table is the other half, and the two are not interchangeable: the
-- file is the bytes, the row is the promise about the bytes.
--
-- Control-plane, because it is authoritative and unreproducible. Nothing
-- on disk records that a client has sent 3 GB of a 4 GB video, nor what
-- the finished file is supposed to weigh or hash. Deriving the offset from
-- os.Stat would recover only how far we got, losing the declared size and
-- signature — which are exactly what make the completion check possible.
--
-- No FK to libraries: the same deliberate omission as library_events and
-- job_runs, so DeleteLibrary purges these by hand along with the staged
-- files.
CREATE TABLE IF NOT EXISTS upload_sessions (
  id         TEXT PRIMARY KEY,           -- also the staging filename stem
  library    TEXT NOT NULL,
  user_id    TEXT NOT NULL DEFAULT '',   -- who opened it
  device_id  TEXT NOT NULL DEFAULT '',   -- which device, once device tokens exist
  filename   TEXT NOT NULL DEFAULT '',   -- as declared, for the eventual placement
  ext        TEXT NOT NULL DEFAULT '',   -- sanitized (staging.SafeExt); the ONLY
                                         -- part of filename that reaches the disk
  size       INTEGER NOT NULL DEFAULT 0, -- declared total bytes
  csig       TEXT NOT NULL DEFAULT '',   -- declared content signature, verified at commit
  dest_dir   TEXT NOT NULL DEFAULT '',   -- caller-chosen destination directory;
                                         -- '' = let the library's placement
                                         -- policy decide (config.InboxDir)
  received   INTEGER NOT NULL DEFAULT 0, -- bytes received; updated once per chunk.
                                         -- Named 'received', not 'offset': OFFSET is a
                                         -- SQLite keyword, and while it survives a CREATE
                                         -- it is a parse hazard in SELECT. The wire field
                                         -- and the Upload-Offset header keep the name.
  created_at INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0,
  expires_at INTEGER NOT NULL DEFAULT 0  -- swept by the upload_sweep job
);
CREATE INDEX IF NOT EXISTS idx_uploads_lib ON upload_sessions(library);
CREATE INDEX IF NOT EXISTS idx_uploads_exp ON upload_sessions(expires_at);

-- settings: server-wide preferences with no natural home on a library.
--
-- Control-plane, and deliberately key/value rather than a column per
-- preference: these are operator choices, not derived state, and a table
-- shape that has to be altered for every new toggle is how a schema grows a
-- migration framework. Unset means "use the built-in default", the same
-- empty-means-default convention the libraries columns follow, so a fresh
-- database needs no seeding and a removed setting leaves no stale row
-- behind to interpret.
-- library_daily: one row per library per day, for the dashboard's activity
-- graphs. LOCAL ONLY — nothing here is uploaded anywhere.
--
-- Control-plane, because it is authoritative and unreproducible: a rescan
-- cannot recover how much was served last Tuesday.
--
-- Two kinds of column, in Prometheus' terms, and mixing them up is how a graph
-- ends up plotting a nonsense sum:
--
--   * COUNTER columns (bytes_sent, writes, events) hold **the day's increase**
--     -- what increase(counter[1d]) would give, not a running total. A flush
--     adds to them, and they never carry over to the next day. Summing a range
--     of days is meaningful; the series is not monotonic across days.
--   * GAUGE columns (files, bytes, trash_bytes) hold the **last sample** of
--     that day. A flush replaces them. Averaging or taking the max over a
--     range is meaningful; summing is not.
--
-- Gauges are sampled at least once a day even when no counter moved, so that
-- growth is continuous: deleting files changes the trash without touching
-- bytes_sent, and a library nobody streams from would otherwise have gaps on
-- exactly the days its trash grew.
--
-- Small by construction: one row per library per day is ~18k rows for ten
-- libraries over five years, which is why years of history fit somewhere
-- nobody notices. It is not a metrics store and must not grow into one — no
-- per-file rows, ever.
CREATE TABLE IF NOT EXISTS library_daily (
  library     TEXT NOT NULL,
  day         TEXT NOT NULL,              -- YYYY-MM-DD, local date
  bytes_sent  INTEGER NOT NULL DEFAULT 0, -- delta
  bytes_recv  INTEGER NOT NULL DEFAULT 0, -- delta: bytes accepted from clients
  uploads     INTEGER NOT NULL DEFAULT 0, -- delta: files committed by upload
  writes      INTEGER NOT NULL DEFAULT 0, -- delta
  events      INTEGER NOT NULL DEFAULT 0, -- delta
  files       INTEGER NOT NULL DEFAULT 0, -- level
  bytes       INTEGER NOT NULL DEFAULT 0, -- level
  trash_bytes INTEGER NOT NULL DEFAULT 0, -- level
  PRIMARY KEY (library, day)
);

CREATE TABLE IF NOT EXISTS settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

-- encoding_profiles: named, server-level "how to re-encode a video"
-- recipes (internal/encodeprofile.Profile owns validation and the actual
-- ffmpeg args; this is only the storage shape). A settingsView pattern (a
-- fixed struct on the existing settings key/value table) was rejected —
-- settingsView's own doc argues for "few, unrelated, read as a group",
-- and a list of user-defined named records is none of those, nor can a
-- settings row hold a list at all. A control-plane table costs one
-- CREATE TABLE IF NOT EXISTS here and needs no schemaVersion bump, unlike
-- adding a column, which needs an ALTER in lateXColumns too (see the codec
-- column below, added after the table already existed on real databases —
-- lateEncodingProfileColumns in internal/db/db.go is the other half).
--
-- crf replaced a "quality" TEXT column (low/medium/high) in the encode UI
-- overhaul tracker item (2026-09-22): a real user directly asked for finer
-- control than three tiers ("I couldn't set q30 or q32 as easily if I
-- wanted to"). migrateEncodingProfileQualityToCRF in db.go is the one-time
-- data migration that resolves each existing row's old enum value to its
-- actual historical CRF (frozen there, independent of
-- internal/encodeprofile, which no longer has the old enum at all) before
-- dropping the now-meaningless quality column, the same "a stale value
-- reads as a behavior that no longer exists" argument reconcileLibraries
-- already makes for dropping convert_mov.
--
-- No FK to anything, and deliberately so, matching every other
-- control-plane table's soft references (collection_items, library_events,
-- ...): a profile never references a library, so DeleteLibrary's hand-purge
-- list gains no new entry for this one.
CREATE TABLE IF NOT EXISTS encoding_profiles (
  id            TEXT PRIMARY KEY,
  name          TEXT NOT NULL UNIQUE,
  codec         TEXT NOT NULL DEFAULT '', -- '' = encodeprofile.DefaultCodec (h265)
  crf           INTEGER NOT NULL DEFAULT 28, -- ffmpeg -crf; see encodeprofile.ValidateCRF for the only bound enforced (0-51)
  audio_bitrate TEXT NOT NULL DEFAULT '', -- '' = encodeprofile.DefaultAudioBitrate
  created_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL
);
`

// derivedDropAuxSQL removes everything hanging off the files table — the
// sync triggers, the external-content FTS index, and the keyword index —
// without touching the table itself. A reshape drops these before swapping
// the table and recreates them after.
const derivedDropAuxSQL = `
DROP TRIGGER IF EXISTS files_ai;
DROP TRIGGER IF EXISTS files_ad;
DROP TRIGGER IF EXISTS files_au;
DROP TABLE IF EXISTS files_fts;
DROP TRIGGER IF EXISTS files_kw_ai;
DROP TRIGGER IF EXISTS files_kw_ad;
DROP TRIGGER IF EXISTS files_kw_au;
DROP TABLE IF EXISTS file_keywords;
`

// derivedDropSQL tears down the whole scan-derived index. Only used to
// clear a partial one before creating it fresh; an existing populated
// index is reshaped instead, never dropped (see reshapeDerived). It never
// touches the control-plane tables.
const derivedDropSQL = derivedDropAuxSQL + `
DROP TABLE IF EXISTS files;
`
