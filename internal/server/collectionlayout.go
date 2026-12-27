package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

const (
	maxLayoutEntries   = 10000
	maxLayoutGroupName = 100
)

var layoutIDRe = regexp.MustCompile(`^[0-9a-f]{24}$`)

// layoutEntry is one row of GET/PUT /api/users/me/collection-layout. The
// array's order is the display order, within each parent.
type layoutEntry struct {
	ID        string `json:"id"`
	ParentID  string `json:"parent_id,omitempty"`
	Kind      string `json:"kind"`
	Name      string `json:"name,omitempty"`
	Hidden    bool   `json:"hidden,omitempty"`
	Collapsed bool   `json:"collapsed,omitempty"`
}

type layoutBody struct {
	Entries []layoutEntry `json:"entries"`
}

// checkLayout validates a layout and trims its group names. A group may
// only be at the top level: storage has a parent id so that nesting can
// come later, but no client draws it yet.
func checkLayout(entries []layoutEntry) error {
	if len(entries) > maxLayoutEntries {
		return fmt.Errorf("too many entries (at most %d)", maxLayoutEntries)
	}
	seen := make(map[string]bool, len(entries))
	groups := map[string]bool{}
	for i := range entries {
		e := &entries[i]
		if !layoutIDRe.MatchString(e.ID) {
			return fmt.Errorf("entry %d: id must be 24 hex digits", i)
		}
		if seen[e.ID] {
			return fmt.Errorf("entry %d: %s is listed twice", i, e.ID)
		}
		seen[e.ID] = true
		switch e.Kind {
		case db.LayoutGroup:
			e.Name = strings.TrimSpace(e.Name)
			if e.Name == "" {
				return fmt.Errorf("entry %d: a group needs a name", i)
			}
			if utf8.RuneCountInString(e.Name) > maxLayoutGroupName {
				return fmt.Errorf("entry %d: a group name is at most %d characters", i, maxLayoutGroupName)
			}
			if e.ParentID != "" {
				return fmt.Errorf("entry %d: a group cannot be inside another group", i)
			}
			groups[e.ID] = true
		case db.LayoutCollection:
			// The name is the collection's own, never a copy of it.
			e.Name, e.Collapsed = "", false
		default:
			return fmt.Errorf("entry %d: kind must be %q or %q", i, db.LayoutGroup, db.LayoutCollection)
		}
	}
	for i, e := range entries {
		if e.ParentID != "" && !groups[e.ParentID] {
			return fmt.Errorf("entry %d: parent_id is not a group in this layout", i)
		}
	}
	return nil
}

// visibleLayout drops the collections the caller cannot see (deleted, or no
// longer shared), so a stored layout never confirms that one exists.
func (s *Server) visibleLayout(r *http.Request, id identity, entries []layoutEntry) ([]layoutEntry, error) {
	colls, err := s.store.ListCollectionsVisibleTo(r.Context(), id.userID, id.admin)
	if err != nil {
		return nil, err
	}
	visible := make(map[string]bool, len(colls))
	for _, c := range colls {
		visible[c.ID] = true
	}
	out := make([]layoutEntry, 0, len(entries))
	for _, e := range entries {
		if e.Kind == db.LayoutGroup || visible[e.ID] {
			out = append(out, e)
		}
	}
	return out, nil
}

// handleCollectionLayoutGet returns how the caller arranges their
// collections. A token or open-mode caller has no account, so no layout:
// an empty one, which reads as "sorted by name".
func (s *Server) handleCollectionLayoutGet(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	if id.userID == "" {
		writeJSON(w, layoutBody{Entries: []layoutEntry{}})
		return
	}
	stored, err := s.store.CollectionLayout(r.Context(), id.userID)
	if err != nil {
		s.internalError(w, err)
		return
	}
	entries := make([]layoutEntry, len(stored))
	for i, e := range stored {
		entries[i] = layoutEntry(e)
	}
	entries, err = s.visibleLayout(r, id, entries)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, layoutBody{Entries: entries})
}

// handleCollectionLayoutPut replaces the caller's layout and returns what
// was stored. It needs no role on any collection: it changes only the
// caller's own list. While impersonating it is the impersonated user's, as
// every other write in "View as" is.
func (s *Server) handleCollectionLayoutPut(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	if id.userID == "" {
		jsonError(w, http.StatusBadRequest, "no user account for this session")
		return
	}
	var body layoutBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Entries == nil {
		// {} would otherwise wipe the layout; clearing it takes [].
		jsonError(w, http.StatusBadRequest, "entries is required")
		return
	}
	if err := checkLayout(body.Entries); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	entries, err := s.visibleLayout(r, id, body.Entries)
	if err != nil {
		s.internalError(w, err)
		return
	}
	stored := make([]db.CollectionLayoutEntry, len(entries))
	for i, e := range entries {
		stored[i] = db.CollectionLayoutEntry(e)
	}
	if err := s.store.SetCollectionLayout(r.Context(), id.userID, stored); err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, layoutBody{Entries: entries})
}
