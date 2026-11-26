package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/passwords"
)

func setPolicy(t *testing.T, h http.Handler, policy string) {
	t.Helper()
	if w := adminReq(t, h, "PATCH", "/api/settings", `{"password_policy":"`+policy+`"}`); w.Code != http.StatusOK {
		t.Fatalf("set policy %q: %d %s", policy, w.Code, w.Body)
	}
}

func errorText(t *testing.T, body []byte) string {
	t.Helper()
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Error
}

// TestPasswordPolicyEnforcedEverywhere: create, admin reset and self-service
// change all apply the policy in force, with the reason in the 400.
func TestPasswordPolicyEnforcedEverywhere(t *testing.T) {
	h, _, _ := testServer(t)
	id := createUser(t, h, `{"username":"bob","password":"passphrase1"}`)
	bob := login(t, h, "bob", "passphrase1")
	setPolicy(t, h, "standard")

	// Create: 11 characters is short under standard; 12 passes.
	w := adminReq(t, h, "POST", "/api/users", `{"username":"carol","password":"q7q7q7q7q7q"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(errorText(t, w.Body.Bytes()), "at least 12") {
		t.Fatalf("create short: %d %s", w.Code, w.Body)
	}
	createUser(t, h, `{"username":"carol","password":"q7q7q7q7q7q7"}`)

	// Create: the username itself is refused, whatever its case.
	w = adminReq(t, h, "POST", "/api/users", `{"username":"longusername2","password":"LongUserName2"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(errorText(t, w.Body.Bytes()), "username") {
		t.Fatalf("password equal to the username: %d %s", w.Code, w.Body)
	}

	// Admin reset: short is refused, 12 characters passes.
	if w = adminReq(t, h, "PATCH", "/api/users/"+id, `{"password":"q7q7q7q7"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("reset to 8 chars under standard: %d %s", w.Code, w.Body)
	}
	if w = adminReq(t, h, "PATCH", "/api/users/"+id, `{"password":"BOBBOBBOBBOB"}`); w.Code != http.StatusOK {
		t.Fatalf("reset to 12 chars: %d %s", w.Code, w.Body)
	}

	// Self-service (the reset revoked bob's session, so sign in again):
	// too long, and too short, are refused with the reason.
	bob = login(t, h, "bob", "BOBBOBBOBBOB")
	long := strings.Repeat("q7", 37)[:73]
	w = jsonReq(t, h, "POST", "/api/users/me/password", `{"current":"BOBBOBBOBBOB","new":"`+long+`"}`, bob)
	if w.Code != http.StatusBadRequest || !strings.Contains(errorText(t, w.Body.Bytes()), "72 bytes") {
		t.Fatalf("73-byte password: %d %s", w.Code, w.Body)
	}
	w = jsonReq(t, h, "POST", "/api/users/me/password", `{"current":"BOBBOBBOBBOB","new":"q7q7q7q7q7"}`, bob)
	if w.Code != http.StatusBadRequest || !strings.Contains(errorText(t, w.Body.Bytes()), "at least 12") {
		t.Fatalf("10-char self-service change: %d %s", w.Code, w.Body)
	}
	w = jsonReq(t, h, "POST", "/api/users/me/password", `{"current":"BOBBOBBOBBOB","new":"q7q7q7q7q7q7q7"}`, bob)
	if w.Code != http.StatusOK {
		t.Fatalf("valid self-service change: %d %s", w.Code, w.Body)
	}
}

// TestPasswordPolicyCommonListUnderHome: the default policy refuses a
// listed password that meets its length.
func TestPasswordPolicyCommonListUnderHome(t *testing.T) {
	h, _, _ := testServer(t)
	w := adminReq(t, h, "POST", "/api/users", `{"username":"dave","password":"Football"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(errorText(t, w.Body.Bytes()), "commonly used") {
		t.Fatalf("listed password: %d %s", w.Code, w.Body)
	}
}

// TestPasswordPolicyChangeKeepsSessions: raising the policy changes what
// new passwords need, not who is signed in.
func TestPasswordPolicyChangeKeepsSessions(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"erin","password":"passphrase1"}`)
	erin := login(t, h, "erin", "passphrase1")
	setPolicy(t, h, "exposed")
	if w := jsonReq(t, h, "GET", "/api/session", "", erin); w.Code != http.StatusOK {
		t.Fatalf("session after policy change: %d %s", w.Code, w.Body)
	}
	// And the old (now too short) password still signs in.
	login(t, h, "erin", "passphrase1")
}

// TestPasswordPolicyFloor: the flag is a floor. The policy in force is the
// stricter of flag and stored choice, and a weaker choice is refused.
func TestPasswordPolicyFloor(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	srv.passwordFloor = passwords.Standard

	w := adminReq(t, h, "PATCH", "/api/settings", `{"password_policy":"home"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("policy below the floor: %d %s", w.Code, w.Body)
	}
	read := func() settingsView {
		var v settingsView
		decodeInto(t, adminReq(t, h, "GET", "/api/settings", ""), &v)
		return v
	}
	v := read()
	if v.PasswordPolicy != "standard" || v.PasswordMinLength != 12 || v.PasswordPolicyFloor != "standard" || v.PasswordPolicyStored != "" {
		t.Fatalf("floor only: %+v %+v", v.PublicSettings, *v.OperationalSettings)
	}
	setPolicy(t, h, "exposed")
	if v = read(); v.PasswordPolicy != "exposed" || v.PasswordMinLength != 14 || v.PasswordPolicyStored != "exposed" {
		t.Fatalf("stricter stored choice: %+v", v.PublicSettings)
	}
	setPolicy(t, h, "")
	if v = read(); v.PasswordPolicy != "standard" || v.PasswordPolicyStored != "" {
		t.Fatalf("cleared: %+v", v.PublicSettings)
	}
	if w := adminReq(t, h, "PATCH", "/api/settings", `{"password_policy":"strict"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown policy: %d", w.Code)
	}
}

// TestLoginRehashesToPolicyCost: a successful login raises an old hash to
// the current policy's cost, keeps the password, and never lowers a cost.
func TestLoginRehashesToPolicyCost(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()
	createUser(t, h, `{"username":"frank","password":"passphrase1"}`)
	cost := func() int {
		u, err := srv.store.GetUserByUsername(ctx, "frank")
		if err != nil {
			t.Fatal(err)
		}
		return u.HashCost()
	}
	if c := cost(); c != 10 {
		t.Fatalf("home hash cost %d, want 10", c)
	}
	setPolicy(t, h, "standard")
	login(t, h, "frank", "passphrase1")
	if c := cost(); c != 11 {
		t.Fatalf("after login under standard: cost %d, want 11", c)
	}
	login(t, h, "frank", "passphrase1") // still the same password
	setPolicy(t, h, "")
	login(t, h, "frank", "passphrase1")
	if c := cost(); c != 11 {
		t.Fatalf("policy lowered: cost went to %d; a login must never lower it", c)
	}
	// A failed login changes nothing.
	setPolicy(t, h, "exposed")
	if w := jsonReq(t, h, "POST", "/api/login", `{"username":"frank","password":"wrong-one"}`, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", w.Code)
	}
	if c := cost(); c != 11 {
		t.Fatalf("failed login rehashed: cost %d", c)
	}
}

// TestSeedAdminMeetsPolicy: the $TIDECOMB_ADMIN_PASSWORD seed is held to
// the policy and fails loudly rather than seeding a weaker admin; once a
// user exists the seed is ignored whatever it says.
func TestSeedAdminMeetsPolicy(t *testing.T) {
	ctx := context.Background()
	store := mtest.Store(t)
	_, err := EnsureAdmin(ctx, store, "admin", "q7q7q7q7q7q7", passwords.Exposed)
	if err == nil || !strings.Contains(err.Error(), "exposed") || !strings.Contains(err.Error(), "at least 14") {
		t.Fatalf("12-char seed under exposed: err %v", err)
	}
	if n, _ := store.CountUsers(ctx); n != 0 {
		t.Fatalf("a refused seed created %d user(s)", n)
	}
	// The stored policy counts too, not only the flag.
	if err := store.SetPasswordPolicy(ctx, "standard"); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureAdmin(ctx, store, "admin", "q7q7q7q7q7q", passwords.Home); err == nil {
		t.Fatal("11-char seed accepted under a stored standard policy")
	}
	created, err := EnsureAdmin(ctx, store, "admin", "q7q7q7q7q7q7q7", passwords.Exposed)
	if err != nil || !created {
		t.Fatalf("14-char seed: created %v, err %v", created, err)
	}
	u, err := store.GetUserByUsername(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if u.HashCost() != passwords.Exposed.Cost() {
		t.Fatalf("seed hashed at cost %d, want %d", u.HashCost(), passwords.Exposed.Cost())
	}
	// Users exist now: a seed that would fail is ignored, not fatal.
	if created, err := EnsureAdmin(ctx, store, "admin", "short", passwords.Exposed); err != nil || created {
		t.Fatalf("seed with users present: created %v, err %v", created, err)
	}
}
