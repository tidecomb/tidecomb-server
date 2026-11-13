// Per-device credentials: minting, revoking, and the narrowing that makes
// one safe to leave on a phone.
package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// deviceTokenTTL is how long a device token lives when the caller does not
// say. Long on purpose: the point of the credential is that a background
// backup does not stop working while nobody is looking at the phone.
const deviceTokenTTL = 365 * 24 * time.Hour

// noteDeviceTokenUse records that a token was seen, in memory.
//
// ⚠️ Never write this through to SQLite here. An upload is one PATCH per
// 8 MiB, so a write on this path would put a contended statement in front
// of every chunk of every upload — the exact shape eventsink.go documents
// as wrong (one writer, so each chunk could wait up to busy_timeout behind
// a scan's batch). The map is flushed by session_sweep.
func (s *Server) noteDeviceTokenUse(id string) {
	now := time.Now().Unix()
	s.devTokenMu.Lock()
	if s.devTokenSeen == nil {
		s.devTokenSeen = map[string]int64{}
	}
	if s.devTokenSeen[id] < now {
		s.devTokenSeen[id] = now
	}
	s.devTokenMu.Unlock()
}

// takeDeviceTokenUses drains the coalesced last_used map for the sweep.
func (s *Server) takeDeviceTokenUses() map[string]int64 {
	s.devTokenMu.Lock()
	defer s.devTokenMu.Unlock()
	if len(s.devTokenSeen) == 0 {
		return nil
	}
	seen := s.devTokenSeen
	s.devTokenSeen = nil
	return seen
}

// ---- API ----

type deviceTokenCreateReq struct {
	Name    string `json:"name"`
	Library string `json:"library"`
	Days    int    `json:"days,omitempty"` // 0 = the default lifetime
}

// deviceTokenCreateResp carries the secret. It is the only time it exists
// outside the client: the server stores a bcrypt hash and cannot show it
// again, which is what makes a leaked listing harmless.
type deviceTokenCreateResp struct {
	Token  string         `json:"token"`
	Detail db.DeviceToken `json:"detail"`
}

// handleDeviceTokensList returns the caller's own tokens. Never anyone
// else's, and never a secret.
func (s *Server) handleDeviceTokensList(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	if id.userID == "" {
		jsonError(w, http.StatusForbidden, "device tokens belong to a user account; sign in to manage them")
		return
	}
	// Same reason as the admin listing: a "last used" that can be a day
	// stale does not answer the question the row is there to answer.
	if seen := s.takeDeviceTokenUses(); len(seen) > 0 {
		if err := s.store.TouchDeviceTokens(r.Context(), seen); err != nil {
			s.internalError(w, err)
			return
		}
	}
	tokens, err := s.store.ListDeviceTokens(r.Context(), id.userID)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, map[string]any{"tokens": tokens})
}

// handleDeviceTokenCreate mints a token for the caller, scoped to one
// library they can already write to.
func (s *Server) handleDeviceTokenCreate(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	if id.userID == "" {
		jsonError(w, http.StatusForbidden, "device tokens belong to a user account; sign in to manage them")
		return
	}
	var req deviceTokenCreateReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	// A library is required, not optional. An unscoped credential on a
	// phone is the thing this feature exists to avoid, and the caller
	// always knows which library they are backing up into.
	if req.Library == "" {
		jsonError(w, http.StatusBadRequest, "library is required: a device token is scoped to one library")
		return
	}
	if !id.canWrite(req.Library) {
		jsonError(w, http.StatusForbidden, "no write access to that library")
		return
	}
	if _, err := s.store.GetLibrary(r.Context(), req.Library); err != nil {
		jsonError(w, http.StatusNotFound, "library not found")
		return
	}
	secret, err := randomSecret()
	if err != nil {
		s.internalError(w, err)
		return
	}
	expires := int64(0)
	if req.Days > 0 {
		expires = time.Now().Add(time.Duration(req.Days) * 24 * time.Hour).Unix()
	} else {
		expires = time.Now().Add(deviceTokenTTL).Unix()
	}
	t := db.DeviceToken{
		ID:        db.NewID(),
		UserID:    id.userID,
		Name:      req.Name,
		Library:   req.Library,
		Scope:     db.ScopeIngest,
		CreatedAt: time.Now().Unix(),
		ExpiresAt: expires,
	}
	if err := s.store.CreateDeviceToken(r.Context(), t, secret); err != nil {
		s.internalError(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, deviceTokenCreateResp{
		Token:  db.DeviceTokenPrefix + t.ID + "_" + secret,
		Detail: t,
	})
}

// handleDeviceTokensAll lists every device token on the server.
//
// It flushes the coalesced last_used map first. The sweep that normally
// writes it runs daily, which is the right cadence for a maintenance job
// and the wrong one for the question this page answers — "which devices
// are still talking to my server" is worthless if the newest figure it can
// show is 23 hours old. Flushing here costs one small write on an
// admin-only page view, not on the upload path.
func (s *Server) handleDeviceTokensAll(w http.ResponseWriter, r *http.Request) {
	if seen := s.takeDeviceTokenUses(); len(seen) > 0 {
		if err := s.store.TouchDeviceTokens(r.Context(), seen); err != nil {
			s.internalError(w, err)
			return
		}
	}
	tokens, err := s.store.AllDeviceTokens(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, map[string]any{"tokens": tokens})
}

// handleDeviceTokenDelete revokes one of the caller's own tokens.
func (s *Server) handleDeviceTokenDelete(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	t, err := s.store.DeviceToken(r.Context(), r.PathValue("id"))
	if err != nil {
		jsonError(w, http.StatusNotFound, "device token not found")
		return
	}
	// Owner or global admin. A revocation must be possible for a phone
	// that is already lost, which is the case this whole endpoint is for.
	if t.UserID != id.userID && !id.admin {
		jsonError(w, http.StatusForbidden, "not your device token")
		return
	}
	if err := s.store.DeleteDeviceToken(r.Context(), t.ID); err != nil {
		s.internalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// randomSecret is the half of a device token that is never stored.
func randomSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
