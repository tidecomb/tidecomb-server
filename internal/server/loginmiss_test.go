package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// TestLoginUnknownUserDoesBcryptWork: an unknown username must cost the
// same bcrypt compare a wrong password does and get the same answer, so
// neither the message nor the response time tells the two apart
// (TC-0182 finding 8).
func TestLoginUnknownUserDoesBcryptWork(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	hash, err := db.HashPassword("right-password")
	if err != nil {
		t.Fatal(err)
	}
	u := db.User{ID: db.NewID(), Username: "alice", PasswordHash: hash, CreatedAt: 1}
	if err := srv.store.CreateUser(context.Background(), &u); err != nil {
		t.Fatal(err)
	}
	var burned []string
	srv.checkMissingUser = func(pw string, _ int) { burned = append(burned, pw) }

	login := func(user, pw string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"username": user, "password": pw})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/api/login", strings.NewReader(string(body))))
		var resp struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return w.Code, resp.Error
	}

	missCode, missMsg := login("nobody", "guess-1")
	if len(burned) != 1 || burned[0] != "guess-1" {
		t.Fatalf("unknown user: dummy compare calls = %q, want one with the submitted password", burned)
	}
	wrongCode, wrongMsg := login("alice", "guess-2")
	if len(burned) != 1 {
		t.Fatalf("known user: dummy compare ran too (%q); the real hash already costs the time", burned)
	}
	if missCode != http.StatusUnauthorized || wrongCode != http.StatusUnauthorized {
		t.Fatalf("codes: unknown user %d, wrong password %d; want 401 for both", missCode, wrongCode)
	}
	if missMsg != wrongMsg || missMsg != "invalid username or password" {
		t.Fatalf("messages differ or changed: unknown user %q, wrong password %q", missMsg, wrongMsg)
	}
	if code, _ := login("alice", "right-password"); code != http.StatusOK {
		t.Fatalf("right password: got %d", code)
	}
}
