package db

import "context"

// LayoutGroup and LayoutCollection are the kinds of CollectionLayoutEntry.
const (
	LayoutGroup      = "group"
	LayoutCollection = "collection"
)

// CollectionLayoutEntry is one row of a user's own arrangement of their
// collections list (TC-0230): a group they made, or where one collection
// sits. It is never a property of the collection, which is often shared:
// one user's groups must not rearrange anyone else's list.
type CollectionLayoutEntry struct {
	// ID is the collection's id, or for a group an id its client minted.
	ID       string
	ParentID string // the group it is in; "" is the top level
	Kind     string // LayoutGroup | LayoutCollection
	Name     string // a group's name; "" for a collection
	Hidden   bool
	// Collapsed is a group's folded state in the sidebar.
	Collapsed bool
}

// CollectionLayout returns a user's layout in display order. Empty means
// never arranged, which clients show as sorted by name.
func (s *Store) CollectionLayout(ctx context.Context, userID string) ([]CollectionLayoutEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, parent_id, kind, name, hidden, collapsed FROM collection_layout
		 WHERE user_id = ? ORDER BY position`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CollectionLayoutEntry
	for rows.Next() {
		var e CollectionLayoutEntry
		if err := rows.Scan(&e.ID, &e.ParentID, &e.Kind, &e.Name, &e.Hidden, &e.Collapsed); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SetCollectionLayout replaces a user's whole layout, in the order given,
// in one transaction. The server layer validates it.
func (s *Store) SetCollectionLayout(ctx context.Context, userID string, entries []CollectionLayoutEntry) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM collection_layout WHERE user_id = ?", userID); err != nil {
		return err
	}
	for i, e := range entries {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO collection_layout(user_id, id, parent_id, kind, name, position, hidden, collapsed)
			 VALUES(?,?,?,?,?,?,?,?)`,
			userID, e.ID, e.ParentID, e.Kind, e.Name, i, b2i(e.Hidden), b2i(e.Collapsed)); err != nil {
			return err
		}
	}
	return tx.Commit()
}
