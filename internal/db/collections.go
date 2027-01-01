package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Collection is one user-owned group of media files: an audio playlist, a
// photo album/favorites, or a video grouping. Membership is by file id
// (see collection_items) so a collection can span any library of its
// media type; sharing is per-user grants (see collection_grants). The
// owner has full control; grants carry RoleAdmin (edit) or RoleViewer.
type Collection struct {
	ID      string
	OwnerID string
	Name    string
	Type    string // "video" | "photo" | "audio" | "mixed" (kinds accepted)
	// Membership is how the member list is produced, a separate axis from
	// Type: MembershipStatic reads collection_items, MembershipDynamic
	// re-runs Query on every read. Empty reads as static, so a row written
	// before saved searches existed needs no backfill.
	Membership string
	// Query is the saved search for a dynamic collection, as JSON in the
	// same wire vocabulary the URL and REST API use. Empty for static.
	Query       string
	Ordered     bool // plays/reads in position order (static only)
	Description string
	// SyncMaxBitrate caps the audio bitrate a device sync downsizes this
	// collection's files to, in ffmpeg -b:a form ("96k"|"128k"|"160k"|"192k").
	// Empty means no cap. Meaningful only when Type is "audio" — validated
	// at the server layer (see syncMaxBitrate in internal/server), not here.
	SyncMaxBitrate string
	// SyncTranscodeVideo is a device sync's policy for a file its platform
	// cannot decode: "transcode" (also what "" means), "skip", "original".
	// Meaningful only when Type is "video" or "mixed" — validated at the
	// server layer (see syncTranscodeVideo in internal/server), not here.
	SyncTranscodeVideo string
	// DefaultView is the layout the dashboard opens this collection in:
	// "list" | "table" | "grid". Empty falls back to the type default,
	// exactly as a library's DefaultView already works — validated at the
	// server layer (see defaultView in internal/server), not here.
	DefaultView string
	// Columns is the ordered list-view column selection, mirroring a
	// library's Columns exactly — including storage (JSON in a TEXT
	// column, empty selection stores as "") and meaning (empty or
	// fully-invalid falls back to the type default). Validated at the
	// server layer (see columns in internal/server), not here.
	Columns []string
	// VolumeLevelingLevel is how far a client raises this collection's quiet
	// songs: one of the Leveling values, or empty for the default, normal
	// (TC-0266). Only an audio collection has the setting; read it through
	// Leveling.
	VolumeLevelingLevel string
	CreatedAt           int64 // unix seconds
	UpdatedAt           int64 // unix seconds
}

// Values for Collection.VolumeLevelingLevel.
const (
	LevelingOff      = "off"
	LevelingNormal   = "normal"
	LevelingStronger = "stronger"
)

// Leveling is the level in force, never empty: normal unless another was
// chosen, and always off for a collection that is not audio-only.
func (c *Collection) Leveling() string {
	switch {
	case c.Type != "audio":
		return LevelingOff
	case c.VolumeLevelingLevel == "":
		return LevelingNormal
	}
	return c.VolumeLevelingLevel
}

// Membership values for Collection.Membership.
const (
	MembershipStatic  = "static"
	MembershipDynamic = "dynamic"
)

// IsDynamic reports whether membership comes from re-running Query rather
// than from collection_items. Empty membership is static, which is what
// every collection written before saved searches existed is.
func (c *Collection) IsDynamic() bool { return c.Membership == MembershipDynamic }

// CollectionGrant is one user's shared access to a collection.
type CollectionGrant struct {
	UserID string
	Role   string // RoleAdmin | RoleViewer
}

// CollectionItem is one membership row: a file id and its order position.
type CollectionItem struct {
	FileID   string
	Position int
	AddedAt  int64 // unix seconds
}

// ErrDuplicateName is returned by CreateCollection/SaveCollection when the
// owner already has a collection with that name (UNIQUE(owner_id, name)).
// Names are unique per owner, never global, so this never leaks another
// user's collection names.
var ErrDuplicateName = errors.New("a collection with that name already exists")

const collectionCols = "id, owner_id, name, type, membership, query, ordered, description, sync_max_bitrate, sync_transcode_video, default_view, columns, volume_leveling_off, volume_leveling_stronger, created_at, updated_at"

func scanCollection(row interface{ Scan(...any) error }) (*Collection, error) {
	var c Collection
	var ordered, levelingOff, levelingStronger int
	var columns string
	if err := row.Scan(&c.ID, &c.OwnerID, &c.Name, &c.Type, &c.Membership, &c.Query,
		&ordered, &c.Description, &c.SyncMaxBitrate, &c.SyncTranscodeVideo, &c.DefaultView, &columns, &levelingOff, &levelingStronger, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	if c.Membership == "" {
		c.Membership = MembershipStatic
	}
	c.Ordered = ordered != 0
	switch {
	case levelingOff != 0:
		c.VolumeLevelingLevel = LevelingOff
	case levelingStronger != 0:
		c.VolumeLevelingLevel = LevelingStronger
	}
	if columns != "" {
		if err := json.Unmarshal([]byte(columns), &c.Columns); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ListCollectionsVisibleTo returns the collections a user may see: their
// own plus any shared with them via a grant. An admin sees every
// collection. Ordered by name.
func (s *Store) ListCollectionsVisibleTo(ctx context.Context, userID string, admin bool) ([]Collection, error) {
	q := "SELECT " + collectionCols + " FROM collections"
	var args []any
	if !admin {
		q += ` WHERE owner_id = ?
		         OR id IN (SELECT collection_id FROM collection_grants WHERE user_id = ?)`
		args = []any{userID, userID}
	}
	q += " ORDER BY name"
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Collection
	for rows.Next() {
		c, err := scanCollection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// GetCollection loads a collection by id (sql.ErrNoRows if absent).
func (s *Store) GetCollection(ctx context.Context, id string) (*Collection, error) {
	return scanCollection(s.db.QueryRowContext(ctx,
		"SELECT "+collectionCols+" FROM collections WHERE id = ?", id))
}

// CreateCollection inserts c, assigning a fresh id if unset. A duplicate
// (owner_id, name) returns ErrDuplicateName.
func (s *Store) CreateCollection(ctx context.Context, c *Collection) error {
	if c.ID == "" {
		c.ID = NewID()
	}
	if c.Membership == "" {
		c.Membership = MembershipStatic
	}
	cols, err := encodeColumns(c.Columns)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		"INSERT INTO collections("+collectionCols+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		c.ID, c.OwnerID, c.Name, c.Type, c.Membership, c.Query,
		b2i(c.Ordered), c.Description, c.SyncMaxBitrate, c.SyncTranscodeVideo, c.DefaultView, cols,
		b2i(c.VolumeLevelingLevel == LevelingOff), b2i(c.VolumeLevelingLevel == LevelingStronger), c.CreatedAt, c.UpdatedAt)
	if IsUniqueViolation(err) {
		return ErrDuplicateName
	}
	return err
}

// SaveCollection updates a collection's mutable fields (name, query,
// ordered, description, sync_max_bitrate, sync_transcode_video,
// default_view, columns and the leveling level) and updated_at; owner_id,
// type and membership are immutable. A rename colliding with the owner's existing collection
// returns ErrDuplicateName.
//
// Query is mutable where Type is not: editing the criteria is the whole
// point of a saved search, whereas which kinds a collection accepts is a
// promise its existing members already satisfy. Membership is immutable
// for the same reason as Type — flipping it would either strand a curated
// file list or invent one. SyncMaxBitrate, SyncTranscodeVideo, DefaultView
// and Columns are each validated against Type at the server layer before
// they ever reach here — this just persists them.
func (s *Store) SaveCollection(ctx context.Context, c *Collection) error {
	cols, err := encodeColumns(c.Columns)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		"UPDATE collections SET name = ?, query = ?, ordered = ?, description = ?, sync_max_bitrate = ?, sync_transcode_video = ?, default_view = ?, columns = ?, volume_leveling_off = ?, volume_leveling_stronger = ?, updated_at = ? WHERE id = ?",
		c.Name, c.Query, b2i(c.Ordered), c.Description, c.SyncMaxBitrate, c.SyncTranscodeVideo, c.DefaultView, cols,
		b2i(c.VolumeLevelingLevel == LevelingOff), b2i(c.VolumeLevelingLevel == LevelingStronger), c.UpdatedAt, c.ID)
	if IsUniqueViolation(err) {
		return ErrDuplicateName
	}
	return err
}

// DeleteCollection removes a collection with its items, its grants and its
// place in every user's layout, in one transaction.
func (s *Store) DeleteCollection(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		"DELETE FROM collection_items WHERE collection_id = ?",
		"DELETE FROM collection_grants WHERE collection_id = ?",
		"DELETE FROM collection_layout WHERE id = ?",
		"DELETE FROM collections WHERE id = ?",
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- grants (sharing) ----

// ListGrants returns a collection's per-user access grants, by user id.
func (s *Store) ListGrants(ctx context.Context, id string) ([]CollectionGrant, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT user_id, role FROM collection_grants WHERE collection_id = ? ORDER BY user_id", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CollectionGrant
	for rows.Next() {
		var g CollectionGrant
		if err := rows.Scan(&g.UserID, &g.Role); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GetGrant returns a user's role on a collection (ok=false if none).
func (s *Store) GetGrant(ctx context.Context, id, userID string) (role string, ok bool, err error) {
	err = s.db.QueryRowContext(ctx,
		"SELECT role FROM collection_grants WHERE collection_id = ? AND user_id = ?", id, userID).
		Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return role, true, nil
}

// SetGrant grants (or re-grants) a user access to a collection at role.
func (s *Store) SetGrant(ctx context.Context, id, userID, role string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO collection_grants(collection_id, user_id, role) VALUES(?,?,?)
		 ON CONFLICT(collection_id, user_id) DO UPDATE SET role = excluded.role`,
		id, userID, role)
	return err
}

// DeleteGrant revokes a user's access to a collection.
func (s *Store) DeleteGrant(ctx context.Context, id, userID string) error {
	_, err := s.db.ExecContext(ctx,
		"DELETE FROM collection_grants WHERE collection_id = ? AND user_id = ?", id, userID)
	return err
}

// ---- items (membership) ----

// ListCollectionItems returns a collection's membership rows in order.
func (s *Store) ListCollectionItems(ctx context.Context, id string) ([]CollectionItem, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT file_id, position, added_at FROM collection_items WHERE collection_id = ? ORDER BY position, added_at", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CollectionItem
	for rows.Next() {
		var it CollectionItem
		if err := rows.Scan(&it.FileID, &it.Position, &it.AddedAt); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// AddCollectionItems appends file ids to a collection after its current
// last position, de-duplicating (an id already present is left untouched),
// and bumps updated_at. Runs in one transaction.
func (s *Store) AddCollectionItems(ctx context.Context, id string, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var maxPos sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		"SELECT max(position) FROM collection_items WHERE collection_id = ?", id).Scan(&maxPos); err != nil {
		return err
	}
	next := 0
	if maxPos.Valid {
		next = int(maxPos.Int64) + 1
	}
	ps, err := tx.PrepareContext(ctx,
		"INSERT OR IGNORE INTO collection_items(collection_id, file_id, position, added_at) VALUES(?,?,?,?)")
	if err != nil {
		return err
	}
	defer ps.Close()
	now := time.Now().Unix()
	for _, fid := range fileIDs {
		res, err := ps.ExecContext(ctx, id, fid, next, now)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			next++ // only advance for a genuinely new member
		}
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE collections SET updated_at = ? WHERE id = ?", now, id); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveCollectionItem removes one file from a collection and bumps
// updated_at.
func (s *Store) RemoveCollectionItem(ctx context.Context, id, fileID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM collection_items WHERE collection_id = ? AND file_id = ?", id, fileID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE collections SET updated_at = ? WHERE id = ?", time.Now().Unix(), id); err != nil {
		return err
	}
	return tx.Commit()
}

// ReorderCollectionItems rewrites item positions to match orderedFileIDs.
// Ids not currently in the collection are ignored; members omitted from
// the list keep their previous position (callers pass the full order).
// Bumps updated_at. Runs in one transaction.
func (s *Store) ReorderCollectionItems(ctx context.Context, id string, orderedFileIDs []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ps, err := tx.PrepareContext(ctx,
		"UPDATE collection_items SET position = ? WHERE collection_id = ? AND file_id = ?")
	if err != nil {
		return err
	}
	defer ps.Close()
	for i, fid := range orderedFileIDs {
		if _, err := ps.ExecContext(ctx, i, id, fid); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE collections SET updated_at = ? WHERE id = ?", time.Now().Unix(), id); err != nil {
		return err
	}
	return tx.Commit()
}

// FreezeCollection converts a dynamic collection to static in place:
// memberFileIDs (already resolved and ordered by the caller — see
// search.Run against the saved query) become its collection_items, in
// that order, and membership flips to static. Query is left untouched: it
// becomes inert provenance, a record of the criteria that produced this
// set, never re-run again. Runs in one transaction.
func (s *Store) FreezeCollection(ctx context.Context, id string, memberFileIDs []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Defensive: a dynamic collection never writes collection_items today
	// (every write handler refuses it), but freezing is one-way and
	// should not risk stacking a fresh set onto stale rows.
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM collection_items WHERE collection_id = ?", id); err != nil {
		return err
	}
	ps, err := tx.PrepareContext(ctx,
		"INSERT INTO collection_items(collection_id, file_id, position, added_at) VALUES(?,?,?,?)")
	if err != nil {
		return err
	}
	defer ps.Close()
	now := time.Now().Unix()
	for i, fid := range memberFileIDs {
		if _, err := ps.ExecContext(ctx, id, fid, i, now); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE collections SET membership = ?, updated_at = ? WHERE id = ?",
		MembershipStatic, now, id); err != nil {
		return err
	}
	return tx.Commit()
}

// CountCollectionItems returns the number of resolvable members (those
// whose file still exists) and their total byte size — for sync planning.
// Members whose file has been purged are not counted.
func (s *Store) CountCollectionItems(ctx context.Context, id string) (count int, totalSize int64, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT count(*), COALESCE(SUM(f.doc->>'size'), 0)
		FROM collection_items ci JOIN files f ON f.id = ci.file_id
		WHERE ci.collection_id = ?`, id).Scan(&count, &totalSize)
	return
}
