package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// An upgrade must keep every sign-in and token, give each session a public id,
// and turn only default-lifetime tokens into idle-expiry ones.
func TestSessionAndTokenUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "preidle.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().Unix()
	if _, err := s.DB().ExecContext(ctx, `
		DROP TABLE sessions;
		CREATE TABLE sessions (
		  id TEXT PRIMARY KEY, user_id TEXT NOT NULL DEFAULT '',
		  impersonate TEXT NOT NULL DEFAULT '',
		  created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL);
		DROP TABLE device_tokens;
		CREATE TABLE device_tokens (
		  id TEXT PRIMARY KEY, user_id TEXT NOT NULL, name TEXT NOT NULL DEFAULT '',
		  hash BLOB NOT NULL, library TEXT NOT NULL DEFAULT '',
		  scope TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL DEFAULT 0,
		  last_used INTEGER NOT NULL DEFAULT 0, expires_at INTEGER NOT NULL DEFAULT 0);`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"s1", "s2"} {
		if _, err := s.DB().ExecContext(ctx,
			`INSERT INTO sessions(id, user_id, created_at, expires_at) VALUES(?,'u1',?,?)`,
			id, now, now+3600); err != nil {
			t.Fatal(err)
		}
	}
	for id, days := range map[string]int64{"default": 365, "chosen": 30} {
		if _, err := s.DB().ExecContext(ctx,
			`INSERT INTO device_tokens(id, user_id, hash, created_at, expires_at) VALUES(?,'u1',x'00',?,?)`,
			id, now, now+days*86400+1); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	rows, err := s2.ListSessions(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].PublicID == "" || rows[0].PublicID == rows[1].PublicID {
		t.Fatalf("sessions = %+v", rows)
	}
	for id, want := range map[string]bool{"default": true, "chosen": false} {
		tok, err := s2.DeviceToken(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if tok.IdleExpiry != want {
			t.Errorf("%s: idle_expiry = %v, want %v", id, tok.IdleExpiry, want)
		}
	}
}
