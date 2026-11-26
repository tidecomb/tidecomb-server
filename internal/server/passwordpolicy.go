package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/passwords"
)

// Password policy (TC-0183, finding 11 of TC-0182). The rules and costs are
// internal/passwords; this file resolves which policy is in force and
// applies it everywhere a password is set: creating a user, an admin reset,
// a self-service change, and the $TIDECOMB_ADMIN_PASSWORD seed.

// EffectivePasswordPolicy is the policy in force: the stricter of floor
// (--password-policy; empty means passwords.Default) and the admin's stored
// choice. A stored value that cannot be read or parsed is an error, never a
// silent fallback to something weaker.
func EffectivePasswordPolicy(ctx context.Context, store *db.Store, floor passwords.Policy) (passwords.Policy, error) {
	if floor == "" {
		floor = passwords.Default
	}
	stored, err := store.PasswordPolicy(ctx)
	if err != nil {
		return "", fmt.Errorf("reading the password policy: %w", err)
	}
	if stored == "" {
		return floor, nil
	}
	p, err := passwords.Parse(stored)
	if err != nil {
		return "", fmt.Errorf("stored password policy: %w", err)
	}
	return passwords.Stricter(floor, p), nil
}

func (s *Server) passwordPolicy(ctx context.Context) (passwords.Policy, error) {
	return EffectivePasswordPolicy(ctx, s.store, s.passwordFloor)
}

// loginCost is the bcrypt cost new hashes are made at, which the login path
// needs for the unknown-user compare and the rehash. Login must work even if
// the policy cannot be read, so that case falls back to the floor's cost.
func (s *Server) loginCost(ctx context.Context) int {
	p, err := s.passwordPolicy(ctx)
	if err != nil {
		return passwords.Stricter(s.passwordFloor, passwords.Default).Cost()
	}
	return p.Cost()
}

// newPasswordHash checks pw against the policy in force for username and
// hashes it at that policy's cost. On failure it has already written the
// response: 400 with the reason for a password the policy refuses, 500 if
// the policy cannot be resolved.
func (s *Server) newPasswordHash(w http.ResponseWriter, r *http.Request, username, pw string) ([]byte, bool) {
	p, err := s.passwordPolicy(r.Context())
	if err != nil {
		s.internalError(w, err)
		return nil, false
	}
	if err := passwords.Check(p, username, pw); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	hash, err := db.HashPasswordCost(pw, p.Cost())
	if err != nil {
		s.internalError(w, err)
		return nil, false
	}
	return hash, true
}

// rehashOnLogin brings u's stored hash up to cost after a successful login,
// the one moment the server holds the plaintext. The password is unchanged
// and so are the user's sessions; only the hash's work factor rises. This is
// how raising the policy reaches existing accounts without anyone changing a
// password, and it keeps a known user's wrong-password time equal to the
// unknown-user compare (finding 8), which runs at the current cost. Never
// lowers a cost. A failure is logged and the login still succeeds: the old
// hash still works.
func (s *Server) rehashOnLogin(ctx context.Context, u *db.User, pw string, cost int) {
	if u.HashCost() >= cost {
		return
	}
	hash, err := db.HashPasswordCost(pw, cost)
	if err == nil {
		err = s.store.SetPassword(ctx, u.ID, hash)
	}
	if err != nil {
		slog.Warn("raising a password hash's cost at login", "user_id", u.ID, "cost", cost, "err", err)
	}
}
