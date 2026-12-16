// Last seen, and renewal on use. A sign-in or API token expires after a
// year without use; the admin can see when each was last used and cut it off.
//
// ⚠️ A request never writes "seen" to SQLite. There is one writer, an upload
// is one PATCH per 8 MiB and a grid is hundreds of thumbnails, so stamps are
// coalesced in memory and flushed by session_sweep, by the admin listings and
// on Close. The one write a request may make is the renewal, at most once a
// day per credential.
package server

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// seenMap coalesces the newest use of each id until the next flush.
type seenMap struct {
	mu sync.Mutex
	m  map[string]int64
}

func (sm *seenMap) note(id string, at int64) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.m == nil {
		sm.m = map[string]int64{}
	}
	if sm.m[id] < at {
		sm.m[id] = at
	}
}

// take drains the map.
func (sm *seenMap) take() map[string]int64 {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	m := sm.m
	sm.m = nil
	return m
}

// flushSeen writes every coalesced stamp.
func (s *Server) flushSeen(ctx context.Context) error {
	if err := s.store.TouchDeviceTokens(ctx, s.takeDeviceTokenUses()); err != nil {
		return err
	}
	if err := s.store.TouchSessions(ctx, s.sessionSeen.take()); err != nil {
		return err
	}
	return s.store.TouchUsers(ctx, s.userSeen.take())
}

// takeDeviceTokenUses drains the coalesced last_used map.
func (s *Server) takeDeviceTokenUses() map[string]int64 {
	return s.tokenSeen.take()
}

// claimRenewal reports whether this request should do id's renewal write, so
// a page of parallel thumbnail requests does it once. release ends the claim.
func (s *Server) claimRenewal(id string) (release func(), ok bool) {
	if _, busy := s.renewing.LoadOrStore(id, true); busy {
		return nil, false
	}
	return func() { s.renewing.Delete(id) }, true
}

// useSession records a request made with a cookie session and, once a day,
// pushes its expiry out and re-sends the cookie to match. sess is updated in
// place. Under "View as" the use counts for the admin, whose session it is.
func (s *Server) useSession(w http.ResponseWriter, r *http.Request, sess *db.Session) {
	now := time.Now()
	s.sessionSeen.note(sess.ID, now.Unix())
	if sess.UserID == "" {
		return // fixed lifetime, see tokenSessionTTL
	}
	s.userSeen.note(sess.UserID, now.Unix())
	if sess.ExpiresAt.Sub(now) > sessionTTL-renewEvery {
		return
	}
	release, ok := s.claimRenewal(sess.ID)
	if !ok {
		return
	}
	defer release()
	renewed := *sess
	renewed.ExpiresAt = now.Add(sessionTTL)
	renewed.LastSeen, renewed.UserAgent, renewed.IP = now.Unix(), clientAgent(r), s.clientIP(r)
	if err := s.store.RenewSession(r.Context(), renewed); err != nil {
		slog.Warn("renewing a session", "err", err) // the next request retries
		return
	}
	*sess = renewed
	s.setSessionCookie(w, r, sess.ID, int(sessionTTL.Seconds()))
}

// useDeviceToken is useSession's counterpart for an API token. A token with a
// chosen number of days keeps its date.
func (s *Server) useDeviceToken(ctx context.Context, t db.DeviceToken) {
	now := time.Now()
	s.tokenSeen.note(t.ID, now.Unix())
	s.userSeen.note(t.UserID, now.Unix())
	if !t.IdleExpiry || time.Unix(t.ExpiresAt, 0).Sub(now) > deviceTokenTTL-renewEvery {
		return
	}
	release, ok := s.claimRenewal(t.ID)
	if !ok {
		return
	}
	defer release()
	if err := s.store.RenewDeviceToken(ctx, t.ID, now.Unix(), now.Add(deviceTokenTTL).Unix()); err != nil {
		slog.Warn("renewing an API token", "err", err)
	}
}
