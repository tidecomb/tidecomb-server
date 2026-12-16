// The admin's view of who is signed in, and revoking a sign-in.
package server

import (
	"net/http"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

type sessionListRow struct {
	db.SessionRow
	Current bool `json:"current,omitempty"` // the session making this request
}

// handleSessionsAll lists every live session on the server.
func (s *Server) handleSessionsAll(w http.ResponseWriter, r *http.Request) {
	if err := s.flushSeen(r.Context()); err != nil {
		s.internalError(w, err)
		return
	}
	sessions, err := s.store.ListSessions(r.Context(), time.Now().Unix())
	if err != nil {
		s.internalError(w, err)
		return
	}
	current := ""
	if sess := caller(r).session; sess != nil {
		current = sess.ID
	}
	out := make([]sessionListRow, len(sessions))
	for i, row := range sessions {
		out[i] = sessionListRow{SessionRow: row, Current: row.ID == current}
	}
	writeJSON(w, map[string]any{"sessions": out})
}

// handleSessionRevoke signs one session out. Its next request gets a 401.
func (s *Server) handleSessionRevoke(w http.ResponseWriter, r *http.Request) {
	found, err := s.store.RevokeSession(r.Context(), r.PathValue("id"))
	if err != nil {
		s.internalError(w, err)
		return
	}
	if !found {
		jsonError(w, http.StatusNotFound, "session not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
