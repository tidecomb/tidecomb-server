package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// jsonReq performs a request with an optional JSON body and session
// cookie, returning the recorder.
func jsonReq(t *testing.T, h http.Handler, method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// adminReq performs a request authenticated with the API token (a
// global admin identity).
func adminReq(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// createUser makes a user via the admin API and returns its id.
func createUser(t *testing.T, h http.Handler, body string) string {
	t.Helper()
	w := adminReq(t, h, "POST", "/api/users", body)
	if w.Code != http.StatusOK {
		t.Fatalf("create user: %d %s", w.Code, w.Body)
	}
	var u struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &u); err != nil {
		t.Fatal(err)
	}
	return u.ID
}

// login signs a user in and returns the session cookie.
func login(t *testing.T, h http.Handler, username, password string) *http.Cookie {
	t.Helper()
	w := jsonReq(t, h, "POST", "/api/login",
		`{"username":"`+username+`","password":"`+password+`"}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("login %s: %d %s", username, w.Code, w.Body)
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			return c
		}
	}
	t.Fatalf("no session cookie from login")
	return nil
}

func TestUserLoginAndRoles(t *testing.T) {
	h, _, alphaID := testServer(t)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	createUser(t, h, `{"username":"outsider","password":"passphrase1"}`)

	// Wrong password → 401.
	if w := jsonReq(t, h, "POST", "/api/login",
		`{"username":"viewer1","password":"wrong"}`, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("bad password login: got %d, want 401", w.Code)
	}

	viewer := login(t, h, "viewer1", "passphrase1")
	outsider := login(t, h, "outsider", "passphrase1")

	// Session reports identity and roles.
	var sess struct {
		Username string            `json:"username"`
		Admin    bool              `json:"admin"`
		Roles    map[string]string `json:"roles"`
	}
	w := jsonReq(t, h, "GET", "/api/session", "", viewer)
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	if sess.Username != "viewer1" || sess.Admin || sess.Roles["clips"] != "viewer" {
		t.Errorf("session info: %+v", sess)
	}

	// Library list is filtered by role.
	var libs []map[string]any
	json.Unmarshal(jsonReq(t, h, "GET", "/api/libraries", "", viewer).Body.Bytes(), &libs)
	if len(libs) != 1 || libs[0]["id"] != "clips" {
		t.Errorf("viewer libraries: %v", libs)
	}
	json.Unmarshal(jsonReq(t, h, "GET", "/api/libraries", "", outsider).Body.Bytes(), &libs)
	if len(libs) != 0 {
		t.Errorf("outsider libraries: %v", libs)
	}

	// Search: viewer sees files, outsider sees nothing.
	if res := searchResults(t, jsonReq(t, h, "GET", "/api/search", "", viewer)); len(res) != 2 {
		t.Errorf("viewer search: %v", res)
	}
	if res := searchResults(t, jsonReq(t, h, "GET", "/api/search", "", outsider)); len(res) != 0 {
		t.Errorf("outsider search: %v", res)
	}
	if w := jsonReq(t, h, "GET", "/api/search?library=clips", "", outsider); w.Code != http.StatusForbidden {
		t.Errorf("outsider scoped search: got %d, want 403", w.Code)
	}

	// Tree and file access follow the same rule.
	if w := jsonReq(t, h, "GET", "/api/libraries/clips/tree", "", viewer); w.Code != http.StatusOK {
		t.Errorf("viewer tree: got %d", w.Code)
	}
	if w := jsonReq(t, h, "GET", "/api/libraries/clips/tree", "", outsider); w.Code != http.StatusForbidden {
		t.Errorf("outsider tree: got %d, want 403", w.Code)
	}
	if w := jsonReq(t, h, "GET", "/api/files/"+alphaID, "", viewer); w.Code != http.StatusOK {
		t.Errorf("viewer file: got %d", w.Code)
	}
	if w := jsonReq(t, h, "GET", "/api/files/"+alphaID, "", outsider); w.Code != http.StatusNotFound {
		t.Errorf("outsider file: got %d, want 404", w.Code)
	}

	// Non-admins cannot touch the user API.
	if w := jsonReq(t, h, "GET", "/api/users", "", viewer); w.Code != http.StatusForbidden {
		t.Errorf("viewer user list: got %d, want 403", w.Code)
	}
}

func TestUserAdminCRUD(t *testing.T) {
	h, _, _ := testServer(t)
	adminID := createUser(t, h, `{"username":"boss","password":"passphrase1","admin":true}`)
	userID := createUser(t, h, `{"username":"worker","password":"passphrase1","roles":{"clips":"admin"}}`)

	// Duplicate username → 409.
	if w := adminReq(t, h, "POST", "/api/users",
		`{"username":"boss","password":"passphrase1"}`); w.Code != http.StatusConflict {
		t.Errorf("duplicate user: got %d, want 409", w.Code)
	}
	// Bad inputs → 400.
	for _, body := range []string{
		`{"username":"bad name!","password":"passphrase1"}`,
		`{"username":"ok","password":"short"}`,
		`{"username":"ok2","password":"passphrase1","roles":{"nope":"viewer"}}`,
		`{"username":"ok3","password":"passphrase1","roles":{"clips":"owner"}}`,
	} {
		if w := adminReq(t, h, "POST", "/api/users", body); w.Code != http.StatusBadRequest {
			t.Errorf("create %s: got %d, want 400", body, w.Code)
		}
	}

	// A user admin can sign in and manage users.
	boss := login(t, h, "boss", "passphrase1")
	var users []userView
	json.Unmarshal(jsonReq(t, h, "GET", "/api/users", "", boss).Body.Bytes(), &users)
	if len(users) != 2 {
		t.Fatalf("user list: %+v", users)
	}

	// Update roles + demote-last-admin guard.
	if w := jsonReq(t, h, "PATCH", "/api/users/"+userID,
		`{"roles":{"clips":"viewer"}}`, boss); w.Code != http.StatusOK {
		t.Fatalf("patch roles: %d %s", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "PATCH", "/api/users/"+adminID,
		`{"admin":false}`, boss); w.Code != http.StatusConflict {
		t.Errorf("demote last admin: got %d, want 409", w.Code)
	}
	if w := jsonReq(t, h, "DELETE", "/api/users/"+adminID, "", boss); w.Code != http.StatusConflict {
		t.Errorf("delete last admin: got %d, want 409", w.Code)
	}

	// Password reset revokes the user's sessions.
	worker := login(t, h, "worker", "passphrase1")
	if w := jsonReq(t, h, "PATCH", "/api/users/"+userID,
		`{"password":"passphrase2"}`, boss); w.Code != http.StatusOK {
		t.Fatalf("reset password: %d %s", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "GET", "/api/session", "", worker); w.Code != http.StatusUnauthorized {
		t.Errorf("session after password reset: got %d, want 401", w.Code)
	}
	login(t, h, "worker", "passphrase2")

	// Delete a user; their login stops working.
	if w := jsonReq(t, h, "DELETE", "/api/users/"+userID, "", boss); w.Code != http.StatusOK {
		t.Fatalf("delete user: %d %s", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "POST", "/api/login",
		`{"username":"worker","password":"passphrase2"}`, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("deleted user login: got %d, want 401", w.Code)
	}
}

func TestImpersonation(t *testing.T) {
	h, _, _ := testServer(t)
	adminID := createUser(t, h, `{"username":"boss","password":"passphrase1","admin":true}`)
	viewerID := createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	boss := login(t, h, "boss", "passphrase1")

	// Impersonating yourself is rejected.
	if w := jsonReq(t, h, "POST", "/api/users/"+adminID+"/impersonate", "", boss); w.Code != http.StatusBadRequest {
		t.Errorf("self impersonation: got %d, want 400", w.Code)
	}

	// Start: same cookie, effective identity becomes the viewer.
	w := jsonReq(t, h, "POST", "/api/users/"+viewerID+"/impersonate", "", boss)
	if w.Code != http.StatusOK {
		t.Fatalf("impersonate: %d %s", w.Code, w.Body)
	}
	var sess struct {
		Username      string `json:"username"`
		Admin         bool   `json:"admin"`
		Impersonating bool   `json:"impersonating"`
		RealUsername  string `json:"real_username"`
	}
	json.Unmarshal(w.Body.Bytes(), &sess)
	if sess.Username != "viewer1" || sess.Admin || !sess.Impersonating || sess.RealUsername != "boss" {
		t.Fatalf("impersonated session: %+v", sess)
	}
	// While impersonating: admin API is off, library view is the viewer's.
	if w := jsonReq(t, h, "GET", "/api/users", "", boss); w.Code != http.StatusForbidden {
		t.Errorf("admin API while impersonating: got %d, want 403", w.Code)
	}
	var libs []map[string]any
	json.Unmarshal(jsonReq(t, h, "GET", "/api/libraries", "", boss).Body.Bytes(), &libs)
	if len(libs) != 1 || libs[0]["id"] != "clips" {
		t.Errorf("libraries while impersonating: %v", libs)
	}

	// Stop: back to the real admin. (Reset sess: absent omitempty
	// fields keep their previous value on Unmarshal.)
	w = jsonReq(t, h, "POST", "/api/impersonate/stop", "", boss)
	sess = struct {
		Username      string `json:"username"`
		Admin         bool   `json:"admin"`
		Impersonating bool   `json:"impersonating"`
		RealUsername  string `json:"real_username"`
	}{}
	json.Unmarshal(w.Body.Bytes(), &sess)
	if sess.Username != "boss" || !sess.Admin || sess.Impersonating {
		t.Fatalf("after stop: %+v", sess)
	}
	if w := jsonReq(t, h, "GET", "/api/users", "", boss); w.Code != http.StatusOK {
		t.Errorf("admin API after stop: got %d", w.Code)
	}

	// A non-admin cannot impersonate.
	viewer := login(t, h, "viewer1", "passphrase1")
	if w := jsonReq(t, h, "POST", "/api/users/"+adminID+"/impersonate", "", viewer); w.Code != http.StatusForbidden {
		t.Errorf("viewer impersonating: got %d, want 403", w.Code)
	}

	// A bearer-token caller has no session: one is created via cookie.
	w = adminReq(t, h, "POST", "/api/users/"+viewerID+"/impersonate", "")
	if w.Code != http.StatusOK {
		t.Fatalf("token impersonate: %d %s", w.Code, w.Body)
	}
	var cookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("token impersonation should set a session cookie")
	}
	w = jsonReq(t, h, "GET", "/api/session", "", cookie)
	json.Unmarshal(w.Body.Bytes(), &sess)
	if sess.Username != "viewer1" || !sess.Impersonating || sess.RealUsername != "token" {
		t.Fatalf("token-based impersonated session: %+v", sess)
	}
}

func TestSelfPasswordChangeAndLogout(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"solo","password":"passphrase1","roles":{"clips":"viewer"}}`)
	solo := login(t, h, "solo", "passphrase1")

	// Wrong current password → 401; token sessions have no account.
	if w := jsonReq(t, h, "POST", "/api/users/me/password",
		`{"current":"wrong","new":"passphrase2"}`, solo); w.Code != http.StatusUnauthorized {
		t.Errorf("wrong current password: got %d, want 401", w.Code)
	}
	if w := adminReq(t, h, "POST", "/api/users/me/password",
		`{"current":"x","new":"passphrase2"}`); w.Code != http.StatusBadRequest {
		t.Errorf("token self-password: got %d, want 400", w.Code)
	}

	other := login(t, h, "solo", "passphrase1") // second session
	if w := jsonReq(t, h, "POST", "/api/users/me/password",
		`{"current":"passphrase1","new":"passphrase2"}`, solo); w.Code != http.StatusOK {
		t.Fatalf("change password: %d %s", w.Code, w.Body)
	}
	// The changing session survives; the other one is revoked.
	if w := jsonReq(t, h, "GET", "/api/session", "", solo); w.Code != http.StatusOK {
		t.Errorf("own session after change: got %d", w.Code)
	}
	if w := jsonReq(t, h, "GET", "/api/session", "", other); w.Code != http.StatusUnauthorized {
		t.Errorf("other session after change: got %d, want 401", w.Code)
	}

	// Logout revokes the session.
	if w := jsonReq(t, h, "POST", "/api/logout", "", solo); w.Code != http.StatusOK {
		t.Fatalf("logout: %d", w.Code)
	}
	if w := jsonReq(t, h, "GET", "/api/session", "", solo); w.Code != http.StatusUnauthorized {
		t.Errorf("session after logout: got %d, want 401", w.Code)
	}
}

func TestUserDirectory(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	viewer := login(t, h, "viewer1", "passphrase1")

	// Any authenticated user can list the directory (id+username only).
	w := jsonReq(t, h, "GET", "/api/users/directory", "", viewer)
	if w.Code != http.StatusOK {
		t.Fatalf("directory: %d %s", w.Code, w.Body)
	}
	var dir []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &dir); err != nil {
		t.Fatal(err)
	}
	if len(dir) != 1 {
		t.Fatalf("want 1 user, got %d", len(dir))
	}
	if dir[0]["username"] != "viewer1" || dir[0]["id"] == nil {
		t.Fatalf("entry missing id/username: %v", dir[0])
	}
	// Must NOT leak the access structure to a non-admin.
	for _, k := range []string{"admin", "roles", "created_at"} {
		if _, ok := dir[0][k]; ok {
			t.Errorf("directory leaks %q", k)
		}
	}
	// The full admin listing is still forbidden to a non-admin.
	if w := jsonReq(t, h, "GET", "/api/users", "", viewer); w.Code != http.StatusForbidden {
		t.Errorf("non-admin full list: got %d, want 403", w.Code)
	}
	// Never public.
	if w := jsonReq(t, h, "GET", "/api/users/directory", "", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("unauth directory: got %d, want 401", w.Code)
	}
}

// TestUserLanguage: an account's interface language is set by an admin
// (create or edit) or by the user themself (PATCH /api/users/me), reported
// on the session, and limited to Auto ("") or db.Languages. The self route
// must not open the admin-only PATCH /api/users/{id} to a non-admin.
func TestUserLanguage(t *testing.T) {
	h, _, _ := testServer(t)

	if w := adminReq(t, h, "POST", "/api/users",
		`{"username":"bad","password":"passphrase1","language":"fr"}`); w.Code != http.StatusBadRequest {
		t.Errorf("create with fr: %d, want 400", w.Code)
	}
	id := createUser(t, h, `{"username":"spanish","password":"passphrase1","language":"es"}`)
	otherID := createUser(t, h, `{"username":"other","password":"passphrase1"}`)

	session := func(c *http.Cookie) string {
		t.Helper()
		var s struct {
			Language *string `json:"language"`
		}
		w := jsonReq(t, h, "GET", "/api/session", "", c)
		if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || s.Language == nil {
			t.Fatalf("session: %d %s", w.Code, w.Body)
		}
		return *s.Language
	}
	userLang := func(id string) string {
		t.Helper()
		var users []userView
		json.Unmarshal(adminReq(t, h, "GET", "/api/users", "").Body.Bytes(), &users)
		for _, u := range users {
			if u.ID == id {
				return u.Language
			}
		}
		t.Fatalf("user %s not listed", id)
		return ""
	}

	c := login(t, h, "spanish", "passphrase1")
	if got := session(c); got != "es" {
		t.Errorf("session language = %q, want es", got)
	}

	// Self-service: back to Auto, and a refused value changes nothing.
	if w := jsonReq(t, h, "PATCH", "/api/users/me", `{"language":""}`, c); w.Code != http.StatusOK {
		t.Fatalf("self PATCH auto: %d %s", w.Code, w.Body)
	}
	if got := session(c); got != "" {
		t.Errorf("after self PATCH: %q, want Auto", got)
	}
	if w := jsonReq(t, h, "PATCH", "/api/users/me", `{"language":"fr"}`, c); w.Code != http.StatusBadRequest {
		t.Errorf("self PATCH fr: %d, want 400", w.Code)
	}
	if got := userLang(id); got != "" {
		t.Errorf("refused value stored: %q", got)
	}

	// The "me" route does not let a non-admin edit someone else.
	if w := jsonReq(t, h, "PATCH", "/api/users/"+otherID, `{"language":"es"}`, c); w.Code != http.StatusForbidden {
		t.Errorf("non-admin PATCH other user: %d, want 403", w.Code)
	}

	// Admin edit; an edit that omits language keeps it.
	if w := adminReq(t, h, "PATCH", "/api/users/"+otherID, `{"language":"es"}`); w.Code != http.StatusOK {
		t.Fatalf("admin PATCH: %d %s", w.Code, w.Body)
	}
	if w := adminReq(t, h, "PATCH", "/api/users/"+otherID, `{"admin":false}`); w.Code != http.StatusOK {
		t.Fatalf("admin PATCH without language: %d %s", w.Code, w.Body)
	}
	if got := userLang(otherID); got != "es" {
		t.Errorf("admin-set language = %q, want es", got)
	}

	// The API token has no account to set a language on.
	if w := adminReq(t, h, "PATCH", "/api/users/me", `{"language":"es"}`); w.Code != http.StatusBadRequest {
		t.Errorf("token self PATCH: %d, want 400", w.Code)
	}
}
