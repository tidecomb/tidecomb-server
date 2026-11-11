package server

import (
	"net/http"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/search"
)

// duplicatesResp is the response for GET /api/tools/duplicates: the
// exact-duplicate groups for one media kind plus their counts.
type duplicatesResp struct {
	Kind       string                  `json:"kind"`
	Groups     []search.DuplicateGroup `json:"groups"`
	GroupCount int                     `json:"group_count"`
	FileCount  int                     `json:"file_count"`
}

// handleDuplicates returns files that share a content signature (exact
// duplicates) grouped together, for one media kind, across libraries the
// caller can read. It reads only the index — no file bytes — because the
// csig grouping is done entirely over stored signatures. Deletion of a
// duplicate is a separate write-gated action (POST /api/files/delete),
// so this read-scoped view never lets a caller act on a library they
// lack write access to.
func (s *Server) handleDuplicates(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	switch config.MediaType(kind) {
	case config.MediaTypeVideo, config.MediaTypePhoto, config.MediaTypeAudio:
	default:
		jsonError(w, http.StatusBadRequest, "kind must be one of: photo, video, audio")
		return
	}
	// nil = global admin (no restriction); a non-admin with no readable
	// libraries gets a non-nil empty slice, which scopes to nothing.
	libs, err := s.readableLibraries(r.Context(), caller(r))
	if err != nil {
		s.internalError(w, err)
		return
	}
	groups, err := search.Duplicates(r.Context(), s.store, kind, libs)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if groups == nil {
		groups = []search.DuplicateGroup{}
	}
	files := 0
	for _, g := range groups {
		files += len(g.Files)
	}
	writeJSON(w, duplicatesResp{Kind: kind, Groups: groups, GroupCount: len(groups), FileCount: files})
}
