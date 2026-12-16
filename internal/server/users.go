// Admin user-management API: CRUD over user accounts and their
// per-library roles, plus self-service password change. All handlers
// except handlePassword are admin-only (wired in New).
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// usernameRe bounds usernames to a safe, lowercase shape.
var usernameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// userView is the API shape of a user (no password hash).
type userView struct {
	ID        string            `json:"id"`
	Username  string            `json:"username"`
	Admin     bool              `json:"admin"`
	Roles     map[string]string `json:"roles"`
	CreatedAt int64             `json:"created_at"`
	Language  string            `json:"language"` // "" = Auto
	LastLogin int64             `json:"last_login,omitempty"`
	LastSeen  int64             `json:"last_seen,omitempty"`
}

func toUserView(u *db.User) userView {
	roles := u.Roles
	if roles == nil {
		roles = map[string]string{}
	}
	return userView{
		ID: u.ID, Username: u.Username, Admin: u.Admin,
		Roles: roles, CreatedAt: u.CreatedAt, Language: u.Language,
		LastLogin: u.LastLogin, LastSeen: u.LastSeen,
	}
}

// errBadUserLanguage is the 400 for a language that is neither Auto ("")
// nor one of db.Languages.
func errBadUserLanguage() string {
	return `language must be "" (Auto) or one of: ` + strings.Join(db.Languages, ", ")
}

func (s *Server) handleUsersList(w http.ResponseWriter, r *http.Request) {
	if err := s.flushSeen(r.Context()); err != nil {
		s.internalError(w, err)
		return
	}
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	out := make([]userView, len(users))
	for i := range users {
		out[i] = toUserView(&users[i])
	}
	writeJSON(w, out)
}

// userDirectoryEntry is the minimal view of a user — just id + username —
// for share/assignment pickers. Unlike userView it omits admin/roles/
// created_at, so exposing it to any authenticated caller reveals only who
// exists, not the access structure.
type userDirectoryEntry struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// handleUserDirectory returns id+username for every account. Available to
// any authenticated user (not admin-only) so a collection owner can pick
// someone to share with; it deliberately exposes no roles or admin flags,
// and — like all /api/users routes — requires a session (never public).
func (s *Server) handleUserDirectory(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	out := make([]userDirectoryEntry, len(users))
	for i := range users {
		out[i] = userDirectoryEntry{ID: users[i].ID, Username: users[i].Username}
	}
	writeJSON(w, out)
}

// validRoles checks a roles map against the configured libraries and
// returns it with empty ("no access") entries dropped.
func (s *Server) validRoles(ctx context.Context, roles map[string]string) (map[string]string, error) {
	clean := make(map[string]string, len(roles))
	for lib, role := range roles {
		if role == "" {
			continue
		}
		if role != db.RoleAdmin && role != db.RoleViewer {
			return nil, fmt.Errorf("invalid role %q for library %q (use %q or %q)",
				role, lib, db.RoleAdmin, db.RoleViewer)
		}
		if _, err := s.library(ctx, lib); err != nil {
			return nil, fmt.Errorf("unknown library %q", lib)
		}
		clean[lib] = role
	}
	return clean, nil
}

func (s *Server) handleUserCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string            `json:"username"`
		Password string            `json:"password"`
		Admin    bool              `json:"admin"`
		Roles    map[string]string `json:"roles"`
		Language string            `json:"language"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !db.ValidUserLanguage(body.Language) {
		jsonError(w, http.StatusBadRequest, errBadUserLanguage())
		return
	}
	body.Username = strings.ToLower(strings.TrimSpace(body.Username))
	if !usernameRe.MatchString(body.Username) || body.Username == "token" {
		jsonError(w, http.StatusBadRequest,
			"invalid username (lowercase letters, digits, . _ -; max 32 chars)")
		return
	}
	roles, err := s.validRoles(r.Context(), body.Roles)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	hash, ok := s.newPasswordHash(w, r, body.Username, body.Password)
	if !ok {
		return
	}
	u := db.User{
		Username: body.Username, PasswordHash: hash,
		Admin: body.Admin, Roles: roles, CreatedAt: time.Now().Unix(),
		Language: body.Language,
	}
	err = s.store.CreateUser(r.Context(), &u)
	if db.IsUniqueViolation(err) {
		jsonError(w, http.StatusConflict, "username already exists")
		return
	}
	if err != nil {
		s.internalError(w, err)
		return
	}
	s.hasUsers.Store(true)
	writeJSON(w, toUserView(&u))
}

// userByID loads the user addressed by the {id} path value, or writes
// an error response and returns nil.
func (s *Server) userByID(w http.ResponseWriter, r *http.Request) *db.User {
	u, err := s.store.GetUser(r.Context(), r.PathValue("id"))
	if err != nil {
		jsonError(w, http.StatusNotFound, "user not found")
		return nil
	}
	return u
}

// otherAdminExists reports whether any admin account besides exclude
// remains — the guard that keeps the last admin from being demoted or
// deleted.
func (s *Server) otherAdminExists(ctx context.Context, exclude string) (bool, error) {
	return s.store.OtherAdminExists(ctx, exclude)
}

func (s *Server) handleUserUpdate(w http.ResponseWriter, r *http.Request) {
	u := s.userByID(w, r)
	if u == nil {
		return
	}
	var body struct {
		Password *string            `json:"password"`
		Admin    *bool              `json:"admin"`
		Roles    *map[string]string `json:"roles"`
		Language *string            `json:"language"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Language != nil {
		if !db.ValidUserLanguage(*body.Language) {
			jsonError(w, http.StatusBadRequest, errBadUserLanguage())
			return
		}
		u.Language = *body.Language
	}

	if body.Admin != nil && *body.Admin != u.Admin {
		if !*body.Admin {
			if ok, err := s.otherAdminExists(r.Context(), u.ID); err != nil {
				s.internalError(w, err)
				return
			} else if !ok {
				jsonError(w, http.StatusConflict, errLastAdmin.Error())
				return
			}
		}
		u.Admin = *body.Admin
	}
	if body.Roles != nil {
		roles, err := s.validRoles(r.Context(), *body.Roles)
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		u.Roles = roles
	}
	passwordChanged := false
	if body.Password != nil {
		hash, ok := s.newPasswordHash(w, r, u.Username, *body.Password)
		if !ok {
			return
		}
		u.PasswordHash = hash
		passwordChanged = true
	}
	if err := s.store.SaveUser(r.Context(), u); err != nil {
		s.internalError(w, err)
		return
	}
	// A reset password revokes the user's existing sessions — and their
	// device tokens. A password is reset because it may be compromised,
	// and leaving a year-long credential on an unknown phone alive would
	// answer only half of that.
	if passwordChanged {
		if err := s.store.DeleteUserSessions(r.Context(), u.ID, ""); err != nil {
			s.internalError(w, err)
			return
		}
		if err := s.store.DeleteUserDeviceTokens(r.Context(), u.ID); err != nil {
			s.internalError(w, err)
			return
		}
	}
	writeJSON(w, toUserView(u))
}

func (s *Server) handleUserDelete(w http.ResponseWriter, r *http.Request) {
	u := s.userByID(w, r)
	if u == nil {
		return
	}
	if u.Admin {
		if ok, err := s.otherAdminExists(r.Context(), u.ID); err != nil {
			s.internalError(w, err)
			return
		} else if !ok {
			jsonError(w, http.StatusConflict, errLastAdmin.Error())
			return
		}
	}
	if err := s.store.DeleteUser(r.Context(), u.ID); err != nil {
		s.internalError(w, err)
		return
	}
	s.store.DeleteUserSessions(r.Context(), u.ID, "")
	// A device token derives its authorization from its owner, so it must
	// not outlive them — otherwise a deleted user's phone keeps uploading.
	s.store.DeleteUserDeviceTokens(r.Context(), u.ID)
	if n, err := s.store.CountUsers(r.Context()); err == nil {
		s.hasUsers.Store(n > 0)
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// handleSelfUpdate lets any signed-in user change their own preferences:
// today only the interface language ({language}, "" = Auto). It changes
// what the account sees, never what it may do, so it needs no admin. A
// token or open-mode caller has no account to change. While impersonating,
// it changes the impersonated user's language, as every other write in
// "View as" acts as that user.
func (s *Server) handleSelfUpdate(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	if id.userID == "" {
		jsonError(w, http.StatusBadRequest, "no user account for this session")
		return
	}
	var body struct {
		Language *string `json:"language"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Language != nil {
		if !db.ValidUserLanguage(*body.Language) {
			jsonError(w, http.StatusBadRequest, errBadUserLanguage())
			return
		}
		if err := s.store.SetUserLanguage(r.Context(), id.userID, *body.Language); err != nil {
			s.internalError(w, err)
			return
		}
		id.language = *body.Language
	}
	writeJSON(w, toSessionInfo(id))
}

// handlePassword lets any signed-in user change their own password
// (token/open-mode callers have no account to change).
func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	if id.userID == "" {
		jsonError(w, http.StatusBadRequest, "no user account for this session")
		return
	}
	var body struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	u, err := s.store.GetUser(r.Context(), id.userID)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if !u.CheckPassword(body.Current) {
		jsonError(w, http.StatusUnauthorized, "current password is incorrect")
		return
	}
	hash, ok := s.newPasswordHash(w, r, u.Username, body.New)
	if !ok {
		return
	}
	if err := s.store.SetPassword(r.Context(), u.ID, hash); err != nil {
		s.internalError(w, err)
		return
	}
	// Revoke every other session for this user; the current one stays.
	except := ""
	if c, err := r.Cookie(sessionCookie); err == nil {
		except = c.Value
	}
	s.store.DeleteUserSessions(r.Context(), u.ID, except)
	// And every device token: "sign out everywhere" that left a phone
	// uploading would not mean what it says.
	s.store.DeleteUserDeviceTokens(r.Context(), u.ID)
	writeJSON(w, map[string]bool{"ok": true})
}
