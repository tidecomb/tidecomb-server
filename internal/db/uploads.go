package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrNoUploadSession means the session id is unknown — expired and swept,
// already completed, or never created.
var ErrNoUploadSession = errors.New("no such upload session")

// UploadSession is one in-flight upload.
//
// Its bytes live at <library>/.mm-staging/<ID><Ext> (internal/staging).
// This is the authoritative half: how far the client has got, and what the
// finished file is declared to be. Neither half is meaningful alone.
type UploadSession struct {
	ID       string `json:"id"`
	Library  string `json:"library"`
	UserID   string `json:"user_id,omitempty"`
	DeviceID string `json:"device_id,omitempty"`
	// Filename as the client declared it, kept for eventual placement.
	// Only Ext — sanitized — ever reaches the filesystem.
	Filename string `json:"filename,omitempty"`
	Ext      string `json:"ext,omitempty"`
	// Size is the declared total. Verified against the staged file at commit.
	Size int64 `json:"size"`
	// Csig is the client's declared content signature, verified at commit
	// against the bytes actually received.
	Csig string `json:"csig,omitempty"`
	// DestDir is the destination directory the caller chose, library-relative
	// and validated at create. Empty means the library's placement policy
	// decides — render the structure template, inbox as fallback.
	//
	// It is stored rather than passed to the commit call because a client
	// that names a destination does so when it still has the user in front
	// of it; the commit may be hours and a process restart later.
	DestDir string `json:"dest_dir,omitempty"`
	// Received is the byte count so far; the wire calls this "offset".
	Received  int64 `json:"offset"`
	CreatedAt int64 `json:"created_at"`
	UpdatedAt int64 `json:"updated_at"`
	ExpiresAt int64 `json:"expires_at"`
}

// Complete reports whether every declared byte has arrived.
func (u UploadSession) Complete() bool { return u.Size > 0 && u.Received >= u.Size }

const uploadColumns = `id, library, user_id, device_id, filename, ext, size, csig,
       dest_dir, received, created_at, updated_at, expires_at`

func scanUpload(row interface{ Scan(...any) error }) (UploadSession, error) {
	var u UploadSession
	err := row.Scan(&u.ID, &u.Library, &u.UserID, &u.DeviceID, &u.Filename, &u.Ext,
		&u.Size, &u.Csig, &u.DestDir, &u.Received, &u.CreatedAt, &u.UpdatedAt, &u.ExpiresAt)
	return u, err
}

// CreateUploadSession records a new session. The caller supplies the id,
// because it is also the staging filename and the file may need to exist
// before the row is useful.
func (s *Store) CreateUploadSession(ctx context.Context, u UploadSession) error {
	now := time.Now().Unix()
	if u.CreatedAt == 0 {
		u.CreatedAt = now
	}
	u.UpdatedAt = now
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO upload_sessions (`+uploadColumns+`)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		u.ID, u.Library, u.UserID, u.DeviceID, u.Filename, u.Ext,
		u.Size, u.Csig, u.DestDir, u.Received, u.CreatedAt, u.UpdatedAt, u.ExpiresAt)
	return err
}

// UploadSession returns one session by id.
func (s *Store) UploadSession(ctx context.Context, id string) (UploadSession, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+uploadColumns+` FROM upload_sessions WHERE id = ?`, id)
	u, err := scanUpload(row)
	if errors.Is(err, sql.ErrNoRows) {
		return UploadSession{}, fmt.Errorf("%w: %s", ErrNoUploadSession, id)
	}
	return u, err
}

// AdvanceUploadSession sets the received-byte count, and pushes the
// expiry out — a client actively sending is not abandoned.
//
// Written as an absolute value rather than an increment, and guarded by
// the offset the caller believed it was appending to. A retried chunk that
// the server already applied must not be counted twice, and the guard is
// what makes the PATCH idempotent: an UPDATE that matches no row tells the
// caller its view of the offset is stale.
func (s *Store) AdvanceUploadSession(ctx context.Context, id string, from, to int64, expiresAt int64) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE upload_sessions SET received = ?, updated_at = ?, expires_at = ?
		 WHERE id = ? AND received = ?`,
		to, time.Now().Unix(), expiresAt, id, from)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrNoUploadSession, id)
	}
	return nil
}

// DeleteUploadSession removes the row. Deleting the staged bytes is the
// caller's job — this package never touches the filesystem.
func (s *Store) DeleteUploadSession(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM upload_sessions WHERE id = ?`, id)
	return err
}

// ExpiredUploadSessions returns sessions whose expiry has passed, for the
// upload_sweep job.
//
// Expiry, not file age: a paused upload's staged file has a stale mtime by
// design — a client may resume days later — so age-of-file is exactly the
// wrong signal, which is why the temp sweeper must not be the thing that
// reclaims these.
func (s *Store) ExpiredUploadSessions(ctx context.Context, now int64) ([]UploadSession, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+uploadColumns+` FROM upload_sessions
		 WHERE expires_at > 0 AND expires_at <= ? ORDER BY expires_at`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UploadSession
	for rows.Next() {
		u, err := scanUpload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// UploadSessionsForLibrary lists a library's in-flight uploads, for
// reporting and for purging when the library is deleted.
func (s *Store) UploadSessionsForLibrary(ctx context.Context, library string) ([]UploadSession, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+uploadColumns+` FROM upload_sessions WHERE library = ? ORDER BY created_at`, library)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UploadSession
	for rows.Next() {
		u, err := scanUpload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
