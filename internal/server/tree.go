package server

import (
	"net/http"
)

// treeNode is one child directory of a library subtree. The tree is
// derived from stored paths (no filesystem access, so offline/unmounted
// libraries stay browsable) and loaded one level at a time
// via ?prefix= so a library of millions of files never builds the
// whole tree at once.
type treeNode struct {
	Name        string `json:"name"`
	Path        string `json:"path"` // full relative directory path
	Files       int    `json:"files"`
	HasChildren bool   `json:"has_children"`
}

// handleTree returns the immediate child directories of ?prefix=
// (empty = top level) within a library, each with a recursive file
// count and whether it has further subdirectories.
func (s *Server) handleTree(w http.ResponseWriter, r *http.Request) {
	libID := r.PathValue("id")
	if _, err := s.library(r.Context(), libID); err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if !caller(r).canRead(libID) {
		jsonError(w, http.StatusForbidden, "no access to this library")
		return
	}
	prefix := r.URL.Query().Get("prefix")
	matchPrefix := ""
	if prefix != "" {
		matchPrefix = prefix + "/"
	}

	kids, err := s.store.TreeChildren(r.Context(), libID, matchPrefix)
	if err != nil {
		s.internalError(w, err)
		return
	}
	nodes := make([]treeNode, 0, len(kids))
	for _, c := range kids {
		nodes = append(nodes, treeNode{
			Name:        c.Name,
			Path:        matchPrefix + c.Name,
			Files:       c.Files,
			HasChildren: c.HasChildren,
		})
	}
	writeJSON(w, nodes)
}
