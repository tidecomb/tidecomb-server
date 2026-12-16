// Session and identity handling: username/password users with
// per-library roles, plus the static API token as a machine credential.
// Browser sessions are server-side documents; the cookie carries only a
// random session id, so individual sessions can be revoked.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/metrics"
	"github.com/tidecomb/tidecomb-server/internal/passwords"
)

const (
	sessionCookie = "tidecomb_session"
	// sessionTTL is how long a user's sign-in survives without being used.
	sessionTTL = 365 * 24 * time.Hour
	// tokenSessionTTL is the fixed life of a session with no account behind
	// it (opened with the static API token, or in open mode). It is never
	// renewed: a leaked token's session would otherwise stay a global admin
	// for as long as it is used, even after the token is changed.
	tokenSessionTTL = 30 * 24 * time.Hour
	// renewEvery bounds how often use writes a new expiry to the database.
	renewEvery = 24 * time.Hour
)

// identity is the resolved caller of a request. The API token and the
// open loopback mode act as a global admin without a user account.
// While impersonating, the fields describe the impersonated user (the
// request is authorized as them); realUsername records who is behind it.
type identity struct {
	username     string
	admin        bool              // global admin: user management + every library
	roles        map[string]string // library id -> db.RoleAdmin / db.RoleViewer
	userID       string            // "" for token/open-mode identities
	impersonated bool
	realUsername string
	// language is the account's interface language (db.User.Language), ""
	// for Auto and for token/open-mode identities. While impersonating it is
	// the target's, so "View as" shows the dashboard in their language.
	language string
	// scope narrows a device-token identity to a subset of the API. It is
	// "" for every human and for the static token, meaning "no narrowing".
	//
	// It is enforced by an ALLOW-LIST at route registration (authIngest),
	// not by weakening canRead/canWrite. A scoped credential loose in the
	// ordinary path would otherwise be one forgotten check away from full
	// access on any of the fifty routes that predate it; this way a route
	// accepts a device token only by saying so.
	scope string
	// tokenID is the device token this identity came from, for last_used.
	tokenID string
	// session is the cookie session this identity came from, nil otherwise.
	session *db.Session
}

// canRead reports whether the caller may see a library at all.
func (id identity) canRead(library string) bool {
	return id.admin || id.roles[library] != ""
}

// canWrite reports whether the caller may modify a library's content.
func (id identity) canWrite(library string) bool {
	return id.admin || id.roles[library] == db.RoleAdmin
}

// libraryIDs returns the library ids the caller may read (admins pass
// allLibs through unchanged).
func (id identity) libraryIDs(allLibs []string) []string {
	if id.admin {
		return allLibs
	}
	out := make([]string, 0, len(id.roles))
	for _, lib := range allLibs {
		if id.roles[lib] != "" {
			out = append(out, lib)
		}
	}
	return out
}

type ctxKey struct{}

// caller returns the request's resolved identity (set by auth).
func caller(r *http.Request) identity {
	id, _ := r.Context().Value(ctxKey{}).(identity)
	return id
}

// openMode reports whether auth is disabled entirely: no token and no
// user accounts (only reachable on loopback; serve refuses otherwise).
func (s *Server) openMode() bool {
	return s.token == "" && !s.hasUsers.Load()
}

// auth wraps API handlers with authentication and stores the caller's
// identity in the request context. A scoped credential (a device token) is
// refused here — see authIngest.
func (s *Server) auth(next http.HandlerFunc) http.Handler {
	return s.authScoped(next, false)
}

// authIngest wraps a route that an ingest-scoped device token may reach.
//
// This is the allow-list, and it is deliberately at route registration
// rather than inside canRead/canWrite. Teaching the permission helpers
// about scope would leave every one of the API's other routes safe only
// for as long as nobody forgets; here, a route that does not say so
// accepts no device token at all. Fail closed, opt in by name.
//
// Note what is NOT wrapped, on purpose: /stream, /thumb and /view. A
// backup uploader has no reason to read a library back, and refusing it
// means a lost phone cannot exfiltrate one. Nor /files/delete, /organize,
// /move or any tag writer: ingest is append-only.
func (s *Server) authIngest(next http.HandlerFunc) http.Handler {
	return s.authScoped(next, true)
}

func (s *Server) authScoped(next http.HandlerFunc, allowScoped bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.identify(r)
		if !ok {
			jsonError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		if id.scope != "" && !allowScoped {
			jsonError(w, http.StatusForbidden,
				"this credential may only upload; sign in for anything else")
			return
		}
		if id.session != nil {
			s.useSession(w, r, id.session)
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
	})
}

// adminOnly further restricts a route to global admins.
func (s *Server) adminOnly(next http.HandlerFunc) http.Handler {
	return s.auth(func(w http.ResponseWriter, r *http.Request) {
		if !caller(r).admin {
			jsonError(w, http.StatusForbidden, "admin access required")
			return
		}
		next(w, r)
	})
}

// identify resolves the caller: bearer token, session cookie, or the
// open loopback mode. ok is false when no valid credential is
// presented. The cookie is consulted even in open mode so a session
// that carries impersonation takes effect there too.
func (s *Server) identify(r *http.Request) (identity, bool) {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		raw := strings.TrimPrefix(h, "Bearer ")
		// Device tokens dispatch on their prefix FIRST, so the static
		// token's path below still sees exactly the input it always did
		// and its constant-time compare is untouched.
		if strings.HasPrefix(raw, db.DeviceTokenPrefix) {
			return s.deviceIdentity(r.Context(), raw)
		}
		if s.token != "" && tokenEqual(raw, s.token) {
			return identity{username: "token", admin: true}, true
		}
		return identity{}, false
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		if id, ok := s.sessionIdentity(r.Context(), c.Value); ok {
			return id, true
		}
	}
	if s.openMode() {
		return identity{admin: true}, true
	}
	return identity{}, false
}

// sessionIdentity loads a session document and its user. Sessions for
// deleted users (or with an unknown id) are invalid.
func (s *Server) sessionIdentity(ctx context.Context, sid string) (identity, bool) {
	sess, err := s.store.GetSession(ctx, sid)
	if err != nil || time.Now().After(sess.ExpiresAt) {
		return identity{}, false
	}
	real := identity{username: "token", admin: true} // opened with the API token
	if sess.UserID != "" {
		u, err := s.store.GetUser(ctx, sess.UserID)
		if err != nil {
			return identity{}, false
		}
		real = identity{username: u.Username, admin: u.Admin, roles: u.Roles, userID: u.ID, language: u.Language}
	}
	// An admin's session may be flagged to act as another user. A
	// deleted target (or a demoted real user) falls back to the real
	// identity.
	if sess.Impersonate != "" && real.admin {
		if t, err := s.store.GetUser(ctx, sess.Impersonate); err == nil {
			return identity{
				username: t.Username, admin: t.Admin, roles: t.Roles, userID: t.ID,
				language: t.Language, impersonated: true, realUsername: real.username,
				session: sess,
			}, true
		}
	}
	real.session = sess
	return real, true
}

// deviceIdentity resolves a device token to the authorization its owner
// holds, then narrows it. It never widens: a token cannot reach a library
// its owner cannot, and cannot be an admin even when its owner is. A phone
// in a pocket must not be a key to every library — which is the whole
// reason this exists rather than handing a client the static token.
//
// Roles are read fresh on every request rather than frozen at creation, so
// revoking a user's access to a library revokes their devices' too.
func (s *Server) deviceIdentity(ctx context.Context, raw string) (identity, bool) {
	id, secret, ok := db.ParseDeviceToken(raw)
	if !ok {
		return identity{}, false
	}
	t, err := s.store.DeviceToken(ctx, id)
	if err != nil {
		return identity{}, false
	}
	// The secret is compared even for an expired token, so probing for
	// live ids cannot be timed against probing for dead ones, and the two
	// are indistinguishable to the caller.
	if !t.CheckSecret(secret) || t.Expired(time.Now().Unix()) {
		return identity{}, false
	}
	u, err := s.store.GetUser(ctx, t.UserID)
	if err != nil {
		return identity{}, false // a token cannot outlive its owner
	}
	roles := u.Roles
	if t.Library != "" {
		// Scoped to one library: keep that role and nothing else. A global
		// admin carries no explicit per-library role, so give the token the
		// one they would have had — still not admin.
		roles = map[string]string{}
		if r := u.Roles[t.Library]; r != "" {
			roles[t.Library] = r
		} else if u.Admin {
			roles[t.Library] = db.RoleAdmin
		}
	} else if u.Admin {
		// An unscoped token owned by a global admin resolves to no
		// libraries at all, since admins hold no explicit roles. Refuse
		// rather than guess: an admin's device token must name its library.
		return identity{}, false
	}
	if len(roles) == 0 {
		return identity{}, false
	}
	s.useDeviceToken(ctx, t)
	return identity{
		username: u.Username,
		admin:    false, // always, even when the owner is a global admin
		roles:    roles,
		userID:   u.ID,
		language: u.Language,
		scope:    t.Scope,
		tokenID:  t.ID,
	}, true
}

func tokenEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// sessionLifetime is how long a session lasts from its last renewal.
func sessionLifetime(userID string) time.Duration {
	if userID == "" {
		return tokenSessionTTL
	}
	return sessionTTL
}

// newSession creates a server-side session for userID (zero = token
// login), optionally already impersonating another user, and returns
// the random session id for the cookie.
func (s *Server) newSession(r *http.Request, userID, impersonate string) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	sid := hex.EncodeToString(buf)
	now := time.Now()
	err := s.store.CreateSession(r.Context(), db.Session{
		ID: sid, UserID: userID, Impersonate: impersonate,
		CreatedAt: now, ExpiresAt: now.Add(sessionLifetime(userID)),
		LastSeen: now.Unix(), UserAgent: clientAgent(r), IP: s.clientIP(r),
	})
	return sid, err
}

// clientAgent is the request's User-Agent, cut to a size worth storing.
func clientAgent(r *http.Request) string {
	ua := r.UserAgent()
	if len(ua) > 300 {
		ua = strings.ToValidUTF8(ua[:300], "")
	}
	return ua
}

// setSessionCookie sets (or, with maxAge -1, clears) the session cookie.
// Secure follows requestSecure: on when the client reached us over HTTPS
// (directly, via a trusted proxy's X-Forwarded-Proto, or forced by
// --secure-cookies), off on plain HTTP, which the LAN and the apps still
// use and where a browser would drop a Secure cookie. The clearing cookie
// carries the same attribute so it replaces the one it clears.
func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, sid string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: sid, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: s.requestSecure(r),
		MaxAge: maxAge,
	})
}

// handleLogin validates a username/password (or the API token) and sets
// the session cookie (which lets <video>/<img> elements authenticate).
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	addr := s.clientIP(r)
	if !s.loginLimiter.allowAddress(addr) {
		s.metrics.LoginAttempt(metrics.LoginRateLimited)
		jsonError(w, http.StatusTooManyRequests, "too many login attempts; try again later")
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Token    string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// A token attempt counts under the empty username.
	username := strings.ToLower(body.Username)
	if !s.loginLimiter.allowAccount(addr, username) {
		s.metrics.LoginAttempt(metrics.LoginRateLimited)
		jsonError(w, http.StatusTooManyRequests, "too many login attempts; try again later")
		return
	}

	var userID string // "" = token session
	switch {
	case body.Username != "":
		cost := s.loginCost(r.Context())
		u, err := s.store.GetUserByUsername(r.Context(), username)
		if err != nil {
			// Same work and same message as a wrong password: response time
			// must not tell a real username from a made-up one.
			s.checkMissingUser(body.Password, cost)
		}
		if err != nil || !u.CheckPassword(body.Password) {
			s.loginFailed(addr, username)
			jsonError(w, http.StatusUnauthorized, "invalid username or password")
			return
		}
		s.rehashOnLogin(r.Context(), u, body.Password, cost)
		userID = u.ID
	case s.token != "" && tokenEqual(body.Token, s.token):
		// token session; userID stays empty
	case s.openMode():
		// nothing to validate; a session is still handed out so the
		// SPA flow works the same
	default:
		s.loginFailed(addr, username)
		jsonError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	s.loginLimiter.succeeded(addr, username)
	s.metrics.LoginAttempt(metrics.LoginOK)

	sid, err := s.newSession(r, userID, "")
	if err != nil {
		s.internalError(w, err)
		return
	}
	if userID != "" {
		// Best effort: the sign-in itself has already succeeded.
		if err := s.store.RecordLogin(r.Context(), userID, time.Now().Unix()); err != nil {
			slog.Warn("recording a sign-in", "err", err)
		}
	}
	s.setSessionCookie(w, r, sid, int(sessionLifetime(userID).Seconds()))
	s.writeSessionInfo(w, r, sid)
}

// loginFailed records a wrong username, password or token: against the
// limiter, in tidecomb_login_attempts_total, and, at the moment an address
// or an account-from-an-address first reaches its limit, as one warning
// (TC-0183). One line per lockout, not per refused attempt, so an attack
// cannot flood the log. It names the client address and which limit was
// reached, never the username: people type passwords into that field.
func (s *Server) loginFailed(addr, username string) {
	s.metrics.LoginAttempt(metrics.LoginBadCredentials)
	accountReached, addressReached := s.loginLimiter.failed(addr, username)
	switch {
	case addressReached:
		slog.Warn("login rate limit reached for an address",
			"client", addr, "failures", loginAddressMax, "window", loginWindow.String())
	case accountReached:
		slog.Warn("login rate limit reached for one account from an address",
			"client", addr, "failures", loginAccountMax, "window", loginWindow.String())
	}
}

// handleLogout revokes the caller's session and clears the cookie.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.store.DeleteSession(r.Context(), c.Value)
	}
	s.setSessionCookie(w, r, "", -1)
	writeJSON(w, map[string]bool{"ok": true})
}

// sessionInfo is what the SPA needs to know about the caller.
type sessionInfo struct {
	OK            bool              `json:"ok"`
	Username      string            `json:"username,omitempty"`
	Admin         bool              `json:"admin"`
	Roles         map[string]string `json:"roles,omitempty"`
	Impersonating bool              `json:"impersonating,omitempty"`
	RealUsername  string            `json:"real_username,omitempty"`
	// Language is the account's own interface language, "" for Auto (and
	// for a token or open-mode caller, who has no account). The server does
	// not resolve Auto: only the client knows its locale (TC-0220 D2).
	Language string `json:"language"`
}

func toSessionInfo(id identity) sessionInfo {
	return sessionInfo{
		OK: true, Username: id.username, Admin: id.admin, Roles: id.roles,
		Impersonating: id.impersonated, RealUsername: id.realUsername,
		Language: id.language,
	}
}

// handleSession reports who the caller is. It also re-sends the session
// cookie with its current lifetime: every client calls this at start, so a
// renewal that first landed on a request whose Set-Cookie nothing stored (a
// media player's) still reaches the client's cookie store.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	if id.session != nil && w.Header().Get("Set-Cookie") == "" {
		s.setSessionCookie(w, r, id.session.ID, int(time.Until(id.session.ExpiresAt).Seconds()))
	}
	writeJSON(w, toSessionInfo(id))
}

// writeSessionInfo responds to a successful login (or impersonation
// change) with the same shape as GET /api/session so the SPA learns
// who it is immediately.
func (s *Server) writeSessionInfo(w http.ResponseWriter, r *http.Request, sid string) {
	id, _ := s.sessionIdentity(r.Context(), sid)
	writeJSON(w, toSessionInfo(id))
}

// handleImpersonateStart flags the caller's session to act as the
// target user, so an admin can see the dashboard exactly as that user
// does. Bearer-token (and open-mode) callers have no session, so one
// is created and its cookie set.
func (s *Server) handleImpersonateStart(w http.ResponseWriter, r *http.Request) {
	target := s.userByID(w, r)
	if target == nil {
		return
	}
	if target.ID == caller(r).userID {
		jsonError(w, http.StatusBadRequest, "already signed in as this user")
		return
	}
	sid := ""
	if c, err := r.Cookie(sessionCookie); err == nil {
		matched, err := s.store.SetImpersonate(r.Context(), c.Value, target.ID)
		if err != nil {
			s.internalError(w, err)
			return
		}
		if matched {
			sid = c.Value
		}
	}
	if sid == "" {
		var err error
		if sid, err = s.newSession(r, "", target.ID); err != nil {
			s.internalError(w, err)
			return
		}
		s.setSessionCookie(w, r, sid, int(tokenSessionTTL.Seconds()))
	}
	s.writeSessionInfo(w, r, sid)
}

// handleImpersonateStop reverts the caller's session to its real
// identity.
func (s *Server) handleImpersonateStop(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "no session")
		return
	}
	if err := s.store.ClearImpersonate(r.Context(), c.Value); err != nil {
		s.internalError(w, err)
		return
	}
	s.writeSessionInfo(w, r, c.Value)
}

// EnsureAdmin seeds the initial admin account when the users collection
// is empty (the TIDECOMB_ADMIN_USER / TIDECOMB_ADMIN_PASSWORD bootstrap). It does
// nothing once any user exists, so a stale env var cannot overwrite a
// changed password.
//
// When it does seed, the password must meet the policy in force (floor is
// --password-policy): a seed that fails it stops startup with the reason,
// rather than quietly creating an admin weaker than the deployment asked
// for. Once users exist the seed is ignored, so a policy raised later does
// not break a server whose environment still carries the old password.
func EnsureAdmin(ctx context.Context, store *db.Store, username, password string, floor passwords.Policy) (created bool, err error) {
	n, err := store.CountUsers(ctx)
	if err != nil || n > 0 {
		return false, err
	}
	policy, err := EffectivePasswordPolicy(ctx, store, floor)
	if err != nil {
		return false, err
	}
	if err := passwords.Check(policy, strings.ToLower(username), password); err != nil {
		return false, fmt.Errorf("$TIDECOMB_ADMIN_PASSWORD does not meet the %s password policy: %w", policy, err)
	}
	hash, err := db.HashPasswordCost(password, policy.Cost())
	if err != nil {
		return false, err
	}
	err = store.CreateUser(ctx, &db.User{
		Username: strings.ToLower(username), PasswordHash: hash,
		Admin: true, CreatedAt: time.Now().Unix(),
	})
	if db.IsUniqueViolation(err) { // lost a race with another seeder
		return false, nil
	}
	return err == nil, err
}

// CountUsers reports how many user accounts exist (used by serve to
// decide whether auth can rely on user logins).
func CountUsers(ctx context.Context, store *db.Store) (int64, error) {
	return store.CountUsers(ctx)
}

var errLastAdmin = errors.New("at least one admin account must remain")
