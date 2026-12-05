package db

import (
	"context"
	"path/filepath"
	"testing"
)

// TestUserLanguageUpgrade: a users table from before the language column
// gains it in place on open, and its accounts read as Auto (""), the
// meaning every account had before the column existed. users is
// control-plane, so this is a guarded ALTER, never a rebuild that would
// lose the accounts.
func TestUserLanguageUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prelanguage-users.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.DB().ExecContext(ctx, `
		DROP TABLE users;
		CREATE TABLE users (
		  id TEXT PRIMARY KEY, username TEXT NOT NULL UNIQUE,
		  password_hash BLOB NOT NULL, admin INTEGER NOT NULL DEFAULT 0,
		  roles TEXT NOT NULL DEFAULT '{}', created_at INTEGER NOT NULL);
		INSERT INTO users(id, username, password_hash, admin, roles, created_at)
		  VALUES('u1', 'viewer1', x'00', 0, '{}', 1);`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	if !hasColumn(t, s2, "users", "language") {
		t.Fatal("users.language was not added")
	}
	u, err := s2.GetUser(ctx, "u1")
	if err != nil {
		t.Fatalf("existing account lost: %v", err)
	}
	if u.Language != "" {
		t.Errorf("upgraded account language = %q, want Auto (\"\")", u.Language)
	}

	if err := s2.SetUserLanguage(ctx, "u1", "es"); err != nil {
		t.Fatal(err)
	}
	if u, _ = s2.GetUser(ctx, "u1"); u.Language != "es" {
		t.Errorf("after SetUserLanguage: %q, want es", u.Language)
	}
	// SaveUser writes the language too, so an admin edit that does not
	// mention it keeps whatever the loaded account carried.
	u.Admin = true
	if err := s2.SaveUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if u, _ = s2.GetUser(ctx, "u1"); u.Language != "es" || !u.Admin {
		t.Errorf("after SaveUser: language %q admin %v", u.Language, u.Admin)
	}
}

func TestValidUserLanguage(t *testing.T) {
	for v, want := range map[string]bool{"": true, "en": true, "es": true, "fr": false, "ES": false, "es-MX": false} {
		if got := ValidUserLanguage(v); got != want {
			t.Errorf("ValidUserLanguage(%q) = %v, want %v", v, got, want)
		}
	}
}
