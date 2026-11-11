package db

import (
	"context"
	"strings"
)

// KeywordsFor returns the current keyword set of each of the given file ids,
// read from the indexed file_keywords table (already normalized). Ids with
// no keywords are absent from the map. It exists for the bulk "add keywords"
// edit, which unions the supplied keywords with each file's existing ones and
// therefore needs to know what each file already carries.
func (s *Store) KeywordsFor(ctx context.Context, ids []string) (map[string][]string, error) {
	out := make(map[string][]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	q := `SELECT file_id, keyword FROM file_keywords WHERE file_id IN (` +
		strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") +
		`) ORDER BY file_id, keyword`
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
		var id, kw string
		if err := rows.Scan(&id, &kw); err != nil {
			return nil, err
		}
		out[id] = append(out[id], kw)
	}
	return out, rows.Err()
}
