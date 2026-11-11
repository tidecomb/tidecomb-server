// Package keywords owns the one normalization rule for user-defined
// keyword tags, shared by every path that reads or writes them (scan
// extraction, the file/bulk editors, and the file writers). Keeping the
// rule in one place is what lets keyword search be case-insensitive by
// construction: values are lowercased on the way in, so an exact,
// index-backed lookup also matches "Game" against a stored "game" without
// any per-query collation.
package keywords

import "strings"

// Normalize canonicalizes a keyword list: each value is trimmed and
// lowercased, empties are dropped, and duplicates are removed keeping the
// first occurrence's order. The result is what gets stored in
// doc.keywords, indexed in file_keywords, and written to the file's tags,
// so all three always agree.
func Normalize(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, v := range in {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// Split parses the comma-separated form used by the UI and the MP4 `keyw`
// atom into a normalized list. Commas are the only separator; a keyword may
// itself contain spaces ("board game").
func Split(s string) []string {
	return Normalize(strings.Split(s, ","))
}

// Join renders a normalized list back to the comma-separated form for
// display and for the single-string `keyw` atom.
func Join(list []string) string {
	return strings.Join(list, ", ")
}
