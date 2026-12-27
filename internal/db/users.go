package db

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Role values a user can hold on a library.
const (
	RoleAdmin  = "admin"  // update metadata, add/remove within the library
	RoleViewer = "viewer" // browse, search, stream; no writes
)

// User is one login account. Admin grants user management and access to
// every library; otherwise Roles maps library id -> RoleAdmin/RoleViewer
// and a library absent from Roles is invisible to the user.
type User struct {
	ID           string
	Username     string
	PasswordHash []byte
	Admin        bool
	Roles        map[string]string
	CreatedAt    int64 // unix seconds
	// Language is the account's interface language, one of Languages, or ""
	// for Auto: the client's own locale when a translation exists, else the
	// server's SettingLanguage (TC-0220). A preference, not a permission.
	Language string
	// LastLogin and LastSeen are unix seconds, 0 = never. They live on the
	// account, not the session, so they survive sign-out and expiry. LastSeen
	// is coalesced in memory by the server (TouchUsers).
	LastLogin int64
	LastSeen  int64
}

// CheckPassword reports whether pw matches the stored hash.
func (u *User) CheckPassword(pw string) bool {
	return bcrypt.CompareHashAndPassword(u.PasswordHash, []byte(pw)) == nil
}

// passwordCost is bcrypt's default, the cost HashPassword uses. The server
// hashes at its password policy's cost instead (HashPasswordCost); this one
// remains for seeding and tests.
const passwordCost = bcrypt.DefaultCost

// HashPassword bcrypt-hashes a password at the default cost. A server path
// that sets a password uses HashPasswordCost with the policy's cost.
func HashPassword(pw string) ([]byte, error) {
	return HashPasswordCost(pw, passwordCost)
}

// HashPasswordCost bcrypt-hashes a password at cost, for storage in
// User.PasswordHash. It fails for a password over 72 bytes; callers check
// that first (passwords.Check) so the user sees why.
func HashPasswordCost(pw string, cost int) ([]byte, error) {
	return bcrypt.GenerateFromPassword([]byte(pw), cost)
}

// HashCost is the bcrypt cost u's stored hash was made at, 0 if the hash
// is unreadable.
func (u *User) HashCost() int {
	c, err := bcrypt.Cost(u.PasswordHash)
	if err != nil {
		return 0
	}
	return c
}

var dummy struct {
	mu     sync.Mutex
	hashes map[int][]byte
}

// CheckPasswordForMissingUser spends the bcrypt work a real CheckPassword
// would at cost, against a fixed hash no password matches, so a login for
// an unknown username takes as long as a wrong password for a known one
// (TC-0182 finding 8). Pass the cost new hashes are made at: accounts still
// on an older, cheaper hash are re-hashed at their next login, so that is
// the cost a real account converges on. One hash per cost, made on first
// use; call this at startup so the first miss does not pay for that. It
// always fails; nothing is returned because there is nothing to decide.
func CheckPasswordForMissingUser(pw string, cost int) {
	dummy.mu.Lock()
	h, ok := dummy.hashes[cost]
	if !ok {
		var err error
		// Any fixed input serves: the salt makes the hash unguessable and
		// the result is discarded.
		h, err = bcrypt.GenerateFromPassword([]byte("tidecomb-no-such-user"), cost)
		if err != nil {
			dummy.mu.Unlock()
			panic("db: dummy password hash: " + err.Error())
		}
		if dummy.hashes == nil {
			dummy.hashes = map[int][]byte{}
		}
		dummy.hashes[cost] = h
	}
	dummy.mu.Unlock()
	_ = bcrypt.CompareHashAndPassword(h, []byte(pw))
}

// Session is one server-side browser session. The id is the random
// session id carried by the cookie. UserID is "" for sessions opened
// with the API token. Impersonate, set on an admin's session, makes the
// session act as that user; it is honored only while the session's real
// identity is an admin.
type Session struct {
	ID          string
	UserID      string
	Impersonate string
	CreatedAt   time.Time
	ExpiresAt   time.Time
	// PublicID names the session in the admin listing. ID is the credential
	// itself and must never leave the server in any response.
	PublicID  string
	LastSeen  int64 // unix seconds, 0 = not since the column was added
	UserAgent string
	IP        string
}

// ---- users ----

func rolesJSON(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var u User
	var roles string
	var admin int
	if err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &admin, &roles, &u.CreatedAt, &u.Language,
		&u.LastLogin, &u.LastSeen); err != nil {
		return nil, err
	}
	u.Admin = admin != 0
	if roles != "" && roles != "{}" {
		_ = json.Unmarshal([]byte(roles), &u.Roles)
	}
	return &u, nil
}

const userCols = "id, username, password_hash, admin, roles, created_at, language, last_login, last_seen"

// ListUsers returns every user account.
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+userCols+" FROM users ORDER BY username")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// GetUser loads a user by id (sql.ErrNoRows if absent).
func (s *Store) GetUser(ctx context.Context, id string) (*User, error) {
	return scanUser(s.db.QueryRowContext(ctx, "SELECT "+userCols+" FROM users WHERE id = ?", id))
}

// GetUserByUsername loads a user by username (sql.ErrNoRows if absent).
func (s *Store) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	return scanUser(s.db.QueryRowContext(ctx, "SELECT "+userCols+" FROM users WHERE username = ?", username))
}

// CreateUser inserts u, assigning a fresh id if unset. A duplicate
// username returns an error for which IsUniqueViolation is true.
func (s *Store) CreateUser(ctx context.Context, u *User) error {
	if u.ID == "" {
		u.ID = NewID()
	}
	admin := 0
	if u.Admin {
		admin = 1
	}
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO users("+userCols+") VALUES(?,?,?,?,?,?,?,?,?)",
		u.ID, u.Username, u.PasswordHash, admin, rolesJSON(u.Roles), u.CreatedAt, u.Language, u.LastLogin, u.LastSeen)
	return err
}

// SaveUser writes a user's admin flag, roles, password hash and language.
func (s *Store) SaveUser(ctx context.Context, u *User) error {
	admin := 0
	if u.Admin {
		admin = 1
	}
	_, err := s.db.ExecContext(ctx,
		"UPDATE users SET admin = ?, roles = ?, password_hash = ?, language = ? WHERE id = ?",
		admin, rolesJSON(u.Roles), u.PasswordHash, u.Language, u.ID)
	return err
}

// SetUserLanguage updates only a user's interface language. The caller
// validates it (ValidUserLanguage).
func (s *Store) SetUserLanguage(ctx context.Context, id, language string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE users SET language = ? WHERE id = ?", language, id)
	return err
}

// SetPassword updates only a user's password hash.
func (s *Store) SetPassword(ctx context.Context, id string, hash []byte) error {
	_, err := s.db.ExecContext(ctx, "UPDATE users SET password_hash = ? WHERE id = ?", hash, id)
	return err
}

// DeleteUser removes a user account.
func (s *Store) DeleteUser(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM users WHERE id = ?", id); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM collection_layout WHERE user_id = ?", id)
	return err
}

// CountUsers reports how many user accounts exist.
func (s *Store) CountUsers(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&n)
	return n, err
}

// OtherAdminExists reports whether any admin account other than exclude
// remains (the last-admin guard).
func (s *Store) OtherAdminExists(ctx context.Context, exclude string) (bool, error) {
	var n int64
	err := s.db.QueryRowContext(ctx,
		"SELECT count(*) FROM users WHERE admin = 1 AND id <> ?", exclude).Scan(&n)
	return n > 0, err
}

// RecordLogin stamps a successful sign-in on the account.
func (s *Store) RecordLogin(ctx context.Context, id string, at int64) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE users SET last_login = ?, last_seen = ? WHERE id = ?", at, at, id)
	return err
}

// TouchUsers records when each account was last seen, keyed by user id. Like
// TouchDeviceTokens it takes a coalesced batch, never one request.
func (s *Store) TouchUsers(ctx context.Context, seen map[string]int64) error {
	return s.touch(ctx, "UPDATE users SET last_seen = ? WHERE id = ? AND last_seen < ?", seen)
}

// touch runs one "newest stamp wins" update per entry in one transaction.
// The statement binds (stamp, id, stamp).
func (s *Store) touch(ctx context.Context, query string, seen map[string]int64) error {
	if len(seen) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for id, at := range seen {
		if _, err := stmt.ExecContext(ctx, at, id, at); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- sessions ----

// GetSession loads a session by id (sql.ErrNoRows if absent).
func (s *Store) GetSession(ctx context.Context, id string) (*Session, error) {
	var sess Session
	var created, expires int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id, user_id, impersonate, created_at, expires_at,
		        public_id, last_seen, user_agent, ip
		   FROM sessions WHERE id = ?`, id).
		Scan(&sess.ID, &sess.UserID, &sess.Impersonate, &created, &expires,
			&sess.PublicID, &sess.LastSeen, &sess.UserAgent, &sess.IP)
	if err != nil {
		return nil, err
	}
	sess.CreatedAt = time.Unix(created, 0)
	sess.ExpiresAt = time.Unix(expires, 0)
	return &sess, nil
}

// CreateSession inserts a new session, assigning a PublicID if unset.
func (s *Store) CreateSession(ctx context.Context, sess Session) error {
	if sess.PublicID == "" {
		sess.PublicID = NewID()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions(id, user_id, impersonate, created_at, expires_at,
		        public_id, last_seen, user_agent, ip) VALUES(?,?,?,?,?,?,?,?,?)`,
		sess.ID, sess.UserID, sess.Impersonate, sess.CreatedAt.Unix(), sess.ExpiresAt.Unix(),
		sess.PublicID, sess.LastSeen, sess.UserAgent, sess.IP)
	return err
}

// RenewSession pushes a session's expiry out and refreshes what is known
// about the client holding it. A session revoked meanwhile matches nothing.
func (s *Store) RenewSession(ctx context.Context, sess Session) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET expires_at = ?, last_seen = max(last_seen, ?),
		        user_agent = ?, ip = ? WHERE id = ?`,
		sess.ExpiresAt.Unix(), sess.LastSeen, sess.UserAgent, sess.IP, sess.ID)
	return err
}

// TouchSessions records when each session was last seen, keyed by session id.
func (s *Store) TouchSessions(ctx context.Context, seen map[string]int64) error {
	return s.touch(ctx, "UPDATE sessions SET last_seen = ? WHERE id = ? AND last_seen < ?", seen)
}

// SessionRow is one live session for the admin listing. ID is the credential
// and is never serialized; PublicID is what names the row outside.
type SessionRow struct {
	ID        string `json:"-"`
	PublicID  string `json:"id"`
	UserID    string `json:"user_id,omitempty"`
	Username  string `json:"username"` // "" = signed in with the API token
	CreatedAt int64  `json:"created_at"`
	LastSeen  int64  `json:"last_seen,omitempty"`
	ExpiresAt int64  `json:"expires_at"`
	UserAgent string `json:"user_agent,omitempty"`
	IP        string `json:"ip,omitempty"`
}

// ListSessions returns every session unexpired at now, most recently seen
// first.
func (s *Store) ListSessions(ctx context.Context, now int64) ([]SessionRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.id, s.public_id, s.user_id, COALESCE(u.username, ''),
		        s.created_at, s.last_seen, s.expires_at, s.user_agent, s.ip
		   FROM sessions s
		   LEFT JOIN users u ON u.id = s.user_id
		  WHERE s.expires_at >= ?
		  ORDER BY s.last_seen DESC, s.created_at DESC`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SessionRow{}
	for rows.Next() {
		var r SessionRow
		if err := rows.Scan(&r.ID, &r.PublicID, &r.UserID, &r.Username,
			&r.CreatedAt, &r.LastSeen, &r.ExpiresAt, &r.UserAgent, &r.IP); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RevokeSession removes a session by its public id, reporting whether there
// was one.
func (s *Store) RevokeSession(ctx context.Context, publicID string) (bool, error) {
	if publicID == "" {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE public_id = ?", publicID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SweepSessions deletes every expired session and reports how many went.
//
// SQLite has no TTL index, so expiry is enforced twice: GetSession's
// callers check expires_at on every lookup (so an expired session is never
// honoured), and this reclaims the rows. It is called on open and on the
// scheduler's timer — open alone left a long-running server accumulating
// dead rows forever, which is the clearest case of maintenance attached to
// whatever event happened to be nearby.
func (s *Store) SweepSessions(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE expires_at < unixepoch()")
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteSession removes one session.
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE id = ?", id)
	return err
}

// DeleteUserSessions removes a user's sessions; if exceptID is non-empty
// that session is kept (used to preserve the caller's own session).
func (s *Store) DeleteUserSessions(ctx context.Context, userID, exceptID string) error {
	if exceptID != "" {
		_, err := s.db.ExecContext(ctx,
			"DELETE FROM sessions WHERE user_id = ? AND id <> ?", userID, exceptID)
		return err
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ?", userID)
	return err
}

// SetImpersonate flags a session to act as targetUserID. It reports
// whether a session row matched (false = no such session).
func (s *Store) SetImpersonate(ctx context.Context, sessionID, targetUserID string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		"UPDATE sessions SET impersonate = ? WHERE id = ?", targetUserID, sessionID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ClearImpersonate reverts a session to its real identity.
func (s *Store) ClearImpersonate(ctx context.Context, sessionID string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE sessions SET impersonate = '' WHERE id = ?", sessionID)
	return err
}
