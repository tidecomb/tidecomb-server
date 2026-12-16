package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// ScopeIngest is a device token that may only put bytes into a library.
// It is deliberately not "write": write means "may modify this library's
// content", which includes delete. A credential that lives on a phone
// forever must be append-only, so a lost phone cannot destroy a library —
// nor read one, since an uploader has no reason to stream media back.
const ScopeIngest = "ingest"

// ErrNoDeviceToken means no live token has that id.
var ErrNoDeviceToken = errors.New("no such device token")

// DeviceToken is one long-lived per-device credential. The secret half is
// never stored — only its bcrypt hash — so it is shown to the user once,
// at creation, and cannot be recovered afterwards.
type DeviceToken struct {
	ID        string `json:"id"`
	UserID    string `json:"user_id"`
	Name      string `json:"name,omitempty"`
	Library   string `json:"library,omitempty"` // "" = every library the owner can reach
	Scope     string `json:"scope"`
	CreatedAt int64  `json:"created_at"`
	LastUsed  int64  `json:"last_used,omitempty"` // unix seconds; 0 = never
	ExpiresAt int64  `json:"expires_at,omitempty"`
	// IdleExpiry means ExpiresAt is pushed out while the token is used, so it
	// runs out only after a stretch of inactivity. False for a token created
	// with an explicit number of days, whose date is fixed.
	IdleExpiry bool `json:"idle_expiry,omitempty"`
	hash       []byte
}

// Expired reports whether the token's lifetime has run out. A zero
// ExpiresAt never expires — which is the point of a backup credential.
func (t DeviceToken) Expired(now int64) bool {
	return t.ExpiresAt > 0 && t.ExpiresAt <= now
}

// CheckSecret reports whether secret matches the stored hash.
func (t DeviceToken) CheckSecret(secret string) bool {
	return bcrypt.CompareHashAndPassword(t.hash, []byte(secret)) == nil
}

const deviceTokenCols = `id, user_id, name, hash, library, scope,
       created_at, last_used, expires_at, idle_expiry`

func scanDeviceToken(row interface{ Scan(...any) error }) (DeviceToken, error) {
	var t DeviceToken
	err := row.Scan(&t.ID, &t.UserID, &t.Name, &t.hash, &t.Library, &t.Scope,
		&t.CreatedAt, &t.LastUsed, &t.ExpiresAt, &t.IdleExpiry)
	return t, err
}

// CreateDeviceToken stores a token, hashing the secret. The caller keeps
// the plaintext secret; there is no way back to it from here.
func (s *Store) CreateDeviceToken(ctx context.Context, t DeviceToken, secret string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(secret), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if t.CreatedAt == 0 {
		t.CreatedAt = time.Now().Unix()
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO device_tokens (`+deviceTokenCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.UserID, t.Name, hash, t.Library, t.Scope,
		t.CreatedAt, t.LastUsed, t.ExpiresAt, t.IdleExpiry)
	return err
}

// DeviceToken loads a token by id. It does not check expiry or the
// secret — the caller does both, so that an expired token and a wrong
// secret are indistinguishable to a client.
func (s *Store) DeviceToken(ctx context.Context, id string) (DeviceToken, error) {
	t, err := scanDeviceToken(s.db.QueryRowContext(ctx,
		`SELECT `+deviceTokenCols+` FROM device_tokens WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return DeviceToken{}, fmt.Errorf("%w: %s", ErrNoDeviceToken, id)
	}
	return t, err
}

// ListDeviceTokens returns a user's tokens, newest first.
func (s *Store) ListDeviceTokens(ctx context.Context, userID string) ([]DeviceToken, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+deviceTokenCols+` FROM device_tokens WHERE user_id = ? ORDER BY created_at DESC`,
		userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DeviceToken{}
	for rows.Next() {
		t, err := scanDeviceToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeviceTokenRow is a token joined to its owner's username, for the admin
// view. The join is done here rather than by the caller because a listing
// of ids nobody can put a name to is not an answer to "which devices are
// connected to my server".
type DeviceTokenRow struct {
	DeviceToken
	Username string `json:"username"`
}

// AllDeviceTokens returns every device token on the server, newest first.
// Admin-only at the API; a server owner has to be able to see which
// devices can reach their libraries without asking each user in turn.
func (s *Store) AllDeviceTokens(ctx context.Context) ([]DeviceTokenRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT t.id, t.user_id, t.name, t.hash, t.library, t.scope,
		        t.created_at, t.last_used, t.expires_at, t.idle_expiry,
		        COALESCE(u.username, '')
		   FROM device_tokens t
		   LEFT JOIN users u ON u.id = t.user_id
		  ORDER BY t.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DeviceTokenRow{}
	for rows.Next() {
		var r DeviceTokenRow
		if err := rows.Scan(&r.ID, &r.UserID, &r.Name, &r.hash, &r.Library, &r.Scope,
			&r.CreatedAt, &r.LastUsed, &r.ExpiresAt, &r.IdleExpiry, &r.Username); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteDeviceToken revokes one token.
func (s *Store) DeleteDeviceToken(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM device_tokens WHERE id = ?`, id)
	return err
}

// SweepDeviceTokens deletes tokens whose lifetime has run out, returning
// how many went. SQLite has no TTL index, so expiry is swept rather than
// enforced — the same reason sessions are, which is why this runs in the
// same job.
func (s *Store) SweepDeviceTokens(ctx context.Context, now int64) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM device_tokens WHERE expires_at > 0 AND expires_at <= ?`, now)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// TouchDeviceTokens records when each token was last used, in one
// statement.
//
// ⚠️ It must never be called per request. An upload is one PATCH per 8 MiB,
// and SQLite has a single writer that every write transaction waits for, up
// to busy_timeout (see Open and eventsink.go). Writing here on the request
// path would put a contended write in front of every chunk of every upload. The server coalesces in
// memory and flushes from the sweep instead.
func (s *Store) TouchDeviceTokens(ctx context.Context, seen map[string]int64) error {
	return s.touch(ctx, "UPDATE device_tokens SET last_used = ? WHERE id = ? AND last_used < ?", seen)
}

// RenewDeviceToken pushes out the expiry of an idle-expiry token and stamps
// its use. The server calls it at most once a day per token.
func (s *Store) RenewDeviceToken(ctx context.Context, id string, used, expires int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE device_tokens SET expires_at = ?, last_used = max(last_used, ?)
		  WHERE id = ? AND idle_expiry = 1`, expires, used, id)
	return err
}

// DeleteUserDeviceTokens revokes every token a user owns. A device token
// derives its authorization from its owner, so it cannot outlive them.
func (s *Store) DeleteUserDeviceTokens(ctx context.Context, userID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM device_tokens WHERE user_id = ?`, userID)
	return err
}

// ParseDeviceToken splits a presented credential into its id and secret.
// The wire format is tcd_<id>_<secret>: the id is public and identifies
// which hash to compare against, so a lookup never has to scan the table.
func ParseDeviceToken(raw string) (id, secret string, ok bool) {
	rest, found := strings.CutPrefix(raw, DeviceTokenPrefix)
	if !found {
		return "", "", false
	}
	id, secret, found = strings.Cut(rest, "_")
	if !found || id == "" || secret == "" {
		return "", "", false
	}
	return id, secret, true
}

// DeviceTokenPrefix marks a credential as a device token so the server can
// dispatch on it before anything else looks at the Authorization header.
const DeviceTokenPrefix = "tcd_"
