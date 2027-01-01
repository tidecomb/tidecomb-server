package db

import (
	"context"
	"path/filepath"
	"testing"
)

// oldFilesSchemaSQL is the derived index as it existed before the `size`
// and `meta_size` generated columns were added — i.e. what a database
// created by an earlier build actually contains. Kept verbatim rather than
// derived from derivedSchemaSQL so this test keeps describing the real
// historical shape as the current schema moves on.
const oldFilesSchemaSQL = `
CREATE TABLE files (
  id   TEXT PRIMARY KEY,
  doc  TEXT NOT NULL,
  library        TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.library')) VIRTUAL,
  path           TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.path')) VIRTUAL,
  type           TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.type')) VIRTUAL,
  mtime          INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.mtime')) VIRTUAL,
  last_seen      INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.last_seen')) VIRTUAL,
  meta_mtime     INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.meta_mtime')) VIRTUAL,
  title          TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.title')) VIRTUAL,
  artist         TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.artist')) VIRTUAL,
  album          TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.album')) VIRTUAL,
  album_artist   TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.album_artist')) VIRTUAL,
  genre          TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.genre')) VIRTUAL,
  comment        TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.comment')) VIRTUAL,
  date           TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.date')) VIRTUAL,
  catalog_number TEXT    GENERATED ALWAYS AS (json_extract(doc,'$.catalog_number')) VIRTUAL,
  rating         INTEGER GENERATED ALWAYS AS (json_extract(doc,'$.rating')) VIRTUAL,
  UNIQUE(library, path)
);`

func columnSet(t *testing.T, s *Store, table string) map[string]bool {
	t.Helper()
	// table_info omits generated columns; table_xinfo includes them.
	rows, err := s.db.Query("PRAGMA table_xinfo(" + table + ")")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk, hidden int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk, &hidden); err != nil {
			t.Fatal(err)
		}
		out[name] = true
	}
	return out
}

// TestOpenUpgradesDerivedColumns is the regression test for a real
// breakage: `size` and `meta_size` were added to the schema without any
// path that adds them to an existing table, so every scan against a
// database created by an older build died with
// "SQL logic error: no such column: meta_size".
//
// The upgrade must also preserve record ids. Collection membership is
// stored as collection_items.file_id and exists nowhere else — not in the
// files themselves — so rebuilding the index from scratch (a
// schemaVersion bump) would silently strand every collection item.
func TestOpenUpgradesDerivedColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	ctx := context.Background()

	// Build a store the old way: open normally, then replace the derived
	// table with its pre-upgrade shape and stamp the version it had.
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"DROP TRIGGER IF EXISTS files_ai", "DROP TRIGGER IF EXISTS files_ad",
		"DROP TRIGGER IF EXISTS files_au", "DROP TABLE IF EXISTS files_fts",
		"DROP TABLE IF EXISTS files", oldFilesSchemaSQL,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("building the old schema (%s): %v", stmt, err)
		}
	}
	if cols := columnSet(t, s, "files"); cols["size"] || cols["meta_size"] {
		t.Fatal("precondition: the old schema must not have the new columns")
	}
	// A row and a collection item pointing at it, as a real database has.
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO files(id, doc) VALUES('abc123', json('{"library":"clips","path":"a.mp4","type":"video","size":42,"mtime":7}'))`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO collections(id, owner_id, name, type, created_at, updated_at)
		 VALUES('c1','u1','Faves','video',0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO collection_items(collection_id, file_id, position, added_at)
		 VALUES('c1','abc123',0,0)`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Reopening must repair the table in place.
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopening an old database: %v", err)
	}
	defer s2.Close()

	cols := columnSet(t, s2, "files")
	for _, want := range []string{"size", "meta_size"} {
		if !cols[want] {
			t.Errorf("column %q missing after upgrade", want)
		}
	}

	// The predicate that used to fail must now run.
	if _, err := s2.PendingFiles(ctx, "clips", false); err != nil {
		t.Fatalf("PendingFiles after upgrade: %v", err)
	}

	// size is a pure function of the document, so it is populated for rows
	// written long before the column existed.
	var size int64
	if err := s2.db.QueryRowContext(ctx, `SELECT size FROM files WHERE id='abc123'`).Scan(&size); err != nil {
		t.Fatal(err)
	}
	if size != 42 {
		t.Errorf("size = %d, want 42 (read from the existing document)", size)
	}

	// The id survived, so the collection item still resolves.
	var linked int
	if err := s2.db.QueryRowContext(ctx,
		`SELECT count(*) FROM collection_items ci JOIN files f ON f.id = ci.file_id`).Scan(&linked); err != nil {
		t.Fatal(err)
	}
	if linked != 1 {
		t.Errorf("collection items still linked = %d, want 1 (ids must survive the upgrade)", linked)
	}

	// Idempotent: a third open must not try to re-add the columns.
	s2.Close()
	s3, err := Open(path)
	if err != nil {
		t.Fatalf("reopening an already-upgraded database: %v", err)
	}
	s3.Close()
}

// TestSchemaBumpPreservesIdentity covers the other upgrade path: a real
// schemaVersion bump, which reshapes the files table rather than dropping
// it.
//
// The content of the derived index can always be rebuilt from the files on
// disk; its identity cannot. collection_items.file_id references files.id
// and collection membership is stored nowhere else, so a bump that re-adds
// rows by rescan would silently empty every collection. It must also leave
// the FTS index usable, since that is rebuilt from scratch as part of the
// swap.
func TestSchemaBumpPreservesIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bump.db")
	ctx := context.Background()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seed(t, s, []File{
		{ID: "keepme0000000000000000aa", Library: "clips", Path: "a.mp4",
			Type: "video", Size: 42, Mtime: 7, Title: "Autumn Leaves", Genre: "Jazz"},
		{ID: "keepme0000000000000000bb", Library: "clips", Path: "b.mp4",
			Type: "video", Size: 9, Mtime: 7, Title: "Spring Rain"},
	})
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO collections(id, owner_id, name, type, created_at, updated_at)
		 VALUES('c1','u1','Faves','video',0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO collection_items(collection_id, file_id, position, added_at)
		 VALUES('c1','keepme0000000000000000aa',0,0)`); err != nil {
		t.Fatal(err)
	}
	// Simulate shipping a new schemaVersion: stamp a different one so the
	// next Open takes the bump path.
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("opening after a version change: %v", err)
	}
	defer s2.Close()

	var ver int
	if err := s2.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if ver != schemaVersion {
		t.Errorf("user_version = %d, want %d", ver, schemaVersion)
	}

	// Rows and their ids survive: no rescan needed to get the data back.
	files, err := s2.SearchFiles(ctx, "", nil, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("got %d files after the bump, want 2 (rows must be carried across)", len(files))
	}
	ids := map[string]bool{}
	for _, f := range files {
		ids[f.ID] = true
	}
	if !ids["keepme0000000000000000aa"] || !ids["keepme0000000000000000bb"] {
		t.Errorf("record ids changed across the bump: %v", ids)
	}

	// Generated columns are recomputed from doc by the copy itself.
	if files[0].Title == "" || files[0].Size == 0 {
		t.Errorf("generated columns not populated after reshape: %+v", files[0])
	}

	// The collection item still resolves, which is the point of the reshape.
	var linked int
	if err := s2.db.QueryRowContext(ctx,
		`SELECT count(*) FROM collection_items ci JOIN files f ON f.id = ci.file_id`).Scan(&linked); err != nil {
		t.Fatal(err)
	}
	if linked != 1 {
		t.Errorf("collection items still linked = %d, want 1", linked)
	}

	// The FTS index is rebuilt as part of the swap, so search must work
	// without a rescan — including for rows written before the bump.
	hits, err := s2.SearchFiles(ctx,
		"rowid IN (SELECT rowid FROM files_fts WHERE files_fts MATCH ?)",
		[]any{"autumn"}, "", 0, 0)
	if err != nil {
		t.Fatalf("full-text search after reshape: %v", err)
	}
	if len(hits) != 1 || hits[0].Title != "Autumn Leaves" {
		t.Errorf("FTS after reshape returned %v, want just Autumn Leaves", hits)
	}

	// And the triggers are back, so new writes keep the index in sync.
	if err := s2.PutFile(ctx, File{ID: NewID(), Library: "clips", Path: "c.mp4",
		Type: "video", Title: "Winter Sun"}); err != nil {
		t.Fatal(err)
	}
	hits, err = s2.SearchFiles(ctx,
		"rowid IN (SELECT rowid FROM files_fts WHERE files_fts MATCH ?)",
		[]any{"winter"}, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Errorf("FTS triggers not reinstated after reshape: got %d hits for a new row", len(hits))
	}
}

// oldCollectionsSchemaSQL is the collections table as it existed before
// saved searches — no membership, no query. Kept verbatim for the same
// reason as oldFilesSchemaSQL: it must keep describing the real historical
// shape as the current schema moves on.
const oldCollectionsSchemaSQL = `
CREATE TABLE collections (
  id          TEXT PRIMARY KEY,
  owner_id    TEXT NOT NULL,
  name        TEXT NOT NULL,
  type        TEXT NOT NULL,
  ordered     INTEGER NOT NULL DEFAULT 0,
  description TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  UNIQUE(owner_id, name)
);`

// TestOpenUpgradesCollectionColumns guards the trap that collections are
// control-plane: a schemaVersion bump only ever reshapes the *derived*
// half, so a new collections column added to the CREATE TABLE alone would
// exist on fresh databases and be missing on every existing one — and the
// first query naming it would fail with "no such column".
//
// The upgraded rows must also read as static without a backfill, since
// that is what every collection written before saved searches is.
func TestOpenUpgradesCollectionColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	ctx := context.Background()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"DROP TABLE IF EXISTS collections", oldCollectionsSchemaSQL} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("building the old schema (%s): %v", stmt, err)
		}
	}
	if cols := columnSet(t, s, "collections"); cols["membership"] || cols["query"] {
		t.Fatal("precondition: the old schema must not have the new columns")
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO collections(id, owner_id, name, type, ordered, description, created_at, updated_at)
		 VALUES('c1','u1','Faves','video',1,'kept',5,6)`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopening an old database: %v", err)
	}
	defer s2.Close()

	cols := columnSet(t, s2, "collections")
	for _, want := range []string{"membership", "query"} {
		if !cols[want] {
			t.Errorf("column %q missing after upgrade", want)
		}
	}
	c, err := s2.GetCollection(ctx, "c1")
	if err != nil {
		t.Fatalf("reading the pre-existing collection: %v", err)
	}
	if c.IsDynamic() {
		t.Error("a collection written before saved searches must read as static")
	}
	if c.Membership != MembershipStatic || c.Query != "" {
		t.Errorf("upgraded row = %+v, want static with no query", c)
	}
	if c.Name != "Faves" || c.Description != "kept" || !c.Ordered || c.CreatedAt != 5 {
		t.Errorf("upgrade lost authoritative data: %+v", c)
	}
}

// preBitrateCapCollectionsSchemaSQL is the collections table as it existed
// right before sync_max_bitrate — the realistic "old" shape this migration
// actually upgrades from, unlike oldCollectionsSchemaSQL above (which
// predates saved searches too).
const preBitrateCapCollectionsSchemaSQL = `
CREATE TABLE collections (
  id          TEXT PRIMARY KEY,
  owner_id    TEXT NOT NULL,
  name        TEXT NOT NULL,
  type        TEXT NOT NULL,
  membership  TEXT NOT NULL DEFAULT 'static',
  query       TEXT NOT NULL DEFAULT '',
  ordered     INTEGER NOT NULL DEFAULT 0,
  description TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  UNIQUE(owner_id, name)
);`

// TestOpenUpgradesCollectionSyncMaxBitrateColumn guards the same trap as
// TestOpenUpgradesCollectionColumns for the column that followed it: a
// collection written before the sync bitrate cap existed must upgrade with
// no cap (empty), not a stray default that would re-encode audio nobody
// asked to downsize on the very next sync.
func TestOpenUpgradesCollectionSyncMaxBitrateColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	ctx := context.Background()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"DROP TABLE IF EXISTS collections", preBitrateCapCollectionsSchemaSQL} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("building the old schema (%s): %v", stmt, err)
		}
	}
	if cols := columnSet(t, s, "collections"); cols["sync_max_bitrate"] {
		t.Fatal("precondition: the old schema must not have the new column")
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO collections(id, owner_id, name, type, membership, ordered, description, created_at, updated_at)
		 VALUES('c1','u1','Party Mix','audio','static',1,'kept',5,6)`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopening an old database: %v", err)
	}
	defer s2.Close()

	if cols := columnSet(t, s2, "collections"); !cols["sync_max_bitrate"] {
		t.Error("sync_max_bitrate column missing after upgrade")
	}
	c, err := s2.GetCollection(ctx, "c1")
	if err != nil {
		t.Fatalf("reading the pre-existing collection: %v", err)
	}
	if c.SyncMaxBitrate != "" {
		t.Errorf("upgraded row has sync_max_bitrate %q, want empty (no cap)", c.SyncMaxBitrate)
	}
	if c.Name != "Party Mix" || c.Description != "kept" || !c.Ordered || c.CreatedAt != 5 {
		t.Errorf("upgrade lost authoritative data: %+v", c)
	}

	// And the column is writable going forward.
	c.SyncMaxBitrate = "128k"
	c.UpdatedAt = 7
	if err := s2.SaveCollection(ctx, c); err != nil {
		t.Fatalf("save after migration: %v", err)
	}
	if c, _ = s2.GetCollection(ctx, "c1"); c.SyncMaxBitrate != "128k" {
		t.Errorf("sync_max_bitrate not persisted: %+v", c)
	}
}

// preDefaultViewCollectionsSchemaSQL is the collections table as it existed
// right before default_view — the realistic "old" shape this migration
// actually upgrades from, unlike oldCollectionsSchemaSQL above (which
// predates saved searches, the bitrate cap and the transcode-video policy
// too).
const preDefaultViewCollectionsSchemaSQL = `
CREATE TABLE collections (
  id          TEXT PRIMARY KEY,
  owner_id    TEXT NOT NULL,
  name        TEXT NOT NULL,
  type        TEXT NOT NULL,
  membership  TEXT NOT NULL DEFAULT 'static',
  query       TEXT NOT NULL DEFAULT '',
  ordered     INTEGER NOT NULL DEFAULT 0,
  description TEXT NOT NULL DEFAULT '',
  sync_max_bitrate TEXT NOT NULL DEFAULT '',
  sync_transcode_video TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  UNIQUE(owner_id, name)
);`

// TestOpenUpgradesCollectionDefaultViewColumn guards the same trap as
// TestOpenUpgradesCollectionSyncMaxBitrateColumn for the column that
// followed it: a collection written before default_view existed must
// upgrade to empty (fall back to the type default), not a stray value that
// would silently pin every pre-existing collection to a layout an admin
// never chose.
func TestOpenUpgradesCollectionDefaultViewColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	ctx := context.Background()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"DROP TABLE IF EXISTS collections", preDefaultViewCollectionsSchemaSQL} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("building the old schema (%s): %v", stmt, err)
		}
	}
	if cols := columnSet(t, s, "collections"); cols["default_view"] {
		t.Fatal("precondition: the old schema must not have the new column")
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO collections(id, owner_id, name, type, membership, ordered, description, created_at, updated_at)
		 VALUES('c1','u1','Party Mix','audio','static',1,'kept',5,6)`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopening an old database: %v", err)
	}
	defer s2.Close()

	if cols := columnSet(t, s2, "collections"); !cols["default_view"] {
		t.Error("default_view column missing after upgrade")
	}
	c, err := s2.GetCollection(ctx, "c1")
	if err != nil {
		t.Fatalf("reading the pre-existing collection: %v", err)
	}
	if c.DefaultView != "" {
		t.Errorf("upgraded row has default_view %q, want empty (the type default)", c.DefaultView)
	}
	if c.Name != "Party Mix" || c.Description != "kept" || !c.Ordered || c.CreatedAt != 5 {
		t.Errorf("upgrade lost authoritative data: %+v", c)
	}

	// And the column is writable going forward.
	c.DefaultView = "table"
	c.UpdatedAt = 7
	if err := s2.SaveCollection(ctx, c); err != nil {
		t.Fatalf("save after migration: %v", err)
	}
	if c, _ = s2.GetCollection(ctx, "c1"); c.DefaultView != "table" {
		t.Errorf("default_view not persisted: %+v", c)
	}
}

// preColumnsCollectionsSchemaSQL is the collections table as it existed
// right before columns — one column newer than
// preDefaultViewCollectionsSchemaSQL above, following the same "realistic
// old shape" rationale.
const preColumnsCollectionsSchemaSQL = `
CREATE TABLE collections (
  id          TEXT PRIMARY KEY,
  owner_id    TEXT NOT NULL,
  name        TEXT NOT NULL,
  type        TEXT NOT NULL,
  membership  TEXT NOT NULL DEFAULT 'static',
  query       TEXT NOT NULL DEFAULT '',
  ordered     INTEGER NOT NULL DEFAULT 0,
  description TEXT NOT NULL DEFAULT '',
  sync_max_bitrate TEXT NOT NULL DEFAULT '',
  sync_transcode_video TEXT NOT NULL DEFAULT '',
  default_view TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  UNIQUE(owner_id, name)
);`

// TestOpenUpgradesCollectionColumnsColumn guards the same trap as
// TestOpenUpgradesCollectionDefaultViewColumn for the column that followed
// it: a collection written before columns existed must upgrade to empty
// (fall back to the per-type default), not a stray value that would
// silently pin every pre-existing collection to a column set an admin
// never chose.
func TestOpenUpgradesCollectionColumnsColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	ctx := context.Background()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"DROP TABLE IF EXISTS collections", preColumnsCollectionsSchemaSQL} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("building the old schema (%s): %v", stmt, err)
		}
	}
	if cols := columnSet(t, s, "collections"); cols["columns"] {
		t.Fatal("precondition: the old schema must not have the new column")
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO collections(id, owner_id, name, type, membership, ordered, description, default_view, created_at, updated_at)
		 VALUES('c1','u1','Party Mix','audio','static',1,'kept','table',5,6)`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopening an old database: %v", err)
	}
	defer s2.Close()

	if cols := columnSet(t, s2, "collections"); !cols["columns"] {
		t.Error("columns column missing after upgrade")
	}
	c, err := s2.GetCollection(ctx, "c1")
	if err != nil {
		t.Fatalf("reading the pre-existing collection: %v", err)
	}
	if len(c.Columns) != 0 {
		t.Errorf("upgraded row has columns %+v, want empty (the type default)", c.Columns)
	}
	if c.Name != "Party Mix" || c.Description != "kept" || !c.Ordered || c.DefaultView != "table" || c.CreatedAt != 5 {
		t.Errorf("upgrade lost authoritative data: %+v", c)
	}

	// And the column is writable going forward.
	c.Columns = []string{"rating", "title"}
	c.UpdatedAt = 7
	if err := s2.SaveCollection(ctx, c); err != nil {
		t.Fatalf("save after migration: %v", err)
	}
	if c, _ = s2.GetCollection(ctx, "c1"); len(c.Columns) != 2 || c.Columns[0] != "rating" || c.Columns[1] != "title" {
		t.Errorf("columns not persisted: %+v", c)
	}
}

// TestOpenUpgradesCollectionVolumeLeveling: a collection from before the
// setting has it at normal if it is audio, and every level is kept.
func TestOpenUpgradesCollectionVolumeLeveling(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	ctx := context.Background()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS collections", preColumnsCollectionsSchemaSQL,
		`INSERT INTO collections(id, owner_id, name, type, created_at, updated_at)
		 VALUES('c1','u1','Party Mix','audio',5,6), ('c2','u1','Clips','mixed',5,6)`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("building the old schema (%s): %v", stmt, err)
		}
	}
	s.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopening an old database: %v", err)
	}
	defer s2.Close()
	for id, want := range map[string]string{"c1": LevelingNormal, "c2": LevelingOff} {
		c, err := s2.GetCollection(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.Leveling(); got != want {
			t.Errorf("%s: leveling %q after the upgrade, want %q", id, got, want)
		}
	}
	c, _ := s2.GetCollection(ctx, "c1")
	for _, want := range []string{LevelingStronger, LevelingOff, LevelingNormal} {
		c.VolumeLevelingLevel = want
		if err := s2.SaveCollection(ctx, c); err != nil {
			t.Fatal(err)
		}
		if c, _ = s2.GetCollection(ctx, "c1"); c.Leveling() != want {
			t.Errorf("saved %q, read %q", want, c.Leveling())
		}
	}
}

// TestOpenAddsVolumeLevelingStronger: a database whose setting was only on or
// off keeps each collection's choice when "stronger" arrives.
func TestOpenAddsVolumeLevelingStronger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	ctx := context.Background()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"ALTER TABLE collections DROP COLUMN volume_leveling_stronger",
		`INSERT INTO collections(id, owner_id, name, type, volume_leveling_off, created_at, updated_at)
		 VALUES('on','u1','On','audio',0,5,6), ('off','u1','Off','audio',1,5,6)`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("building the old schema (%s): %v", stmt, err)
		}
	}
	s.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopening an old database: %v", err)
	}
	defer s2.Close()
	for id, want := range map[string]string{"on": LevelingNormal, "off": LevelingOff} {
		c, err := s2.GetCollection(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.Leveling(); got != want {
			t.Errorf("%s: leveling %q after the upgrade, want %q", id, got, want)
		}
	}
}

// TestCollectionQueryRoundTrip: the criteria are mutable where the type is
// not, so a saved search can be edited without being recreated.
func TestCollectionQueryRoundTrip(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	c := Collection{
		OwnerID: "u1", Name: "Five star", Type: "photo",
		Membership: MembershipDynamic, Query: `{"min_rating":"5"}`,
		CreatedAt: 1, UpdatedAt: 1,
	}
	if err := s.CreateCollection(ctx, &c); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetCollection(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsDynamic() || got.Query != `{"min_rating":"5"}` {
		t.Fatalf("round-trip = %+v", got)
	}

	got.Query = `{"min_rating":"4","kind":"photo"}`
	got.UpdatedAt = 2
	if err := s.SaveCollection(ctx, got); err != nil {
		t.Fatal(err)
	}
	again, err := s.GetCollection(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Query != `{"min_rating":"4","kind":"photo"}` {
		t.Errorf("query not saved: %+v", again)
	}
	if again.Membership != MembershipDynamic || again.Type != "photo" {
		t.Errorf("membership/type must be immutable: %+v", again)
	}

	// An empty membership on the way in is stored as static, so no caller
	// has to know the default.
	plain := Collection{OwnerID: "u1", Name: "Curated", Type: "photo", CreatedAt: 1, UpdatedAt: 1}
	if err := s.CreateCollection(ctx, &plain); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetCollection(ctx, plain.ID); err != nil {
		t.Fatal(err)
	} else if got.IsDynamic() || got.Membership != MembershipStatic {
		t.Errorf("default membership = %q, want static", got.Membership)
	}
}
