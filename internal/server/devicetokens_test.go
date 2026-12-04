package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// deviceServer seeds a photo library plus a non-admin user who can write
// to it, and mints an ingest token for that user.
func deviceServer(t *testing.T) (*Server, http.Handler, *db.Store, db.User, string) {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()
	lib := config.Library{ID: "photos", Name: "Photos", Path: libPath,
		Type: config.MediaTypePhoto, Structure: config.DefaultStructure(config.MediaTypePhoto)}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	other := config.Library{ID: "vault", Name: "Vault", Path: t.TempDir(), Type: config.MediaTypePhoto}
	if err := s.CreateLibrary(ctx, &other); err != nil {
		t.Fatal(err)
	}
	hash, err := db.HashPassword("pw")
	if err != nil {
		t.Fatal(err)
	}
	u := db.User{ID: db.NewID(), Username: "owner1", PasswordHash: hash,
		Roles: map[string]string{"photos": db.RoleAdmin, "vault": db.RoleAdmin}, CreatedAt: 1}
	if err := s.CreateUser(ctx, &u); err != nil {
		t.Fatal(err)
	}
	srv, h := newServer(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { srv.Close() })

	secret, err := randomSecret()
	if err != nil {
		t.Fatal(err)
	}
	tok := db.DeviceToken{ID: db.NewID(), UserID: u.ID, Name: "phone",
		Library: "photos", Scope: db.ScopeIngest, CreatedAt: time.Now().Unix()}
	if err := s.CreateDeviceToken(ctx, tok, secret); err != nil {
		t.Fatal(err)
	}
	return srv, h, s, u, db.DeviceTokenPrefix + tok.ID + "_" + secret
}

// The allow-list is the security boundary: a device token reaches the
// upload path and nothing else. Everything not explicitly opted in must
// refuse it, including the read paths — a backup uploader has no reason to
// stream a library back, so a lost phone cannot exfiltrate one.
func TestDeviceTokenReachesOnlyIngestRoutes(t *testing.T) {
	_, h, _, _, token := deviceServer(t)

	allowed := []struct{ method, path string }{
		{"GET", "/api/libraries"},
	}
	for _, c := range allowed {
		w := request(t, h, c.method, c.path, token)
		if w.Code == http.StatusForbidden || w.Code == http.StatusUnauthorized {
			t.Errorf("%s %s: got %d, want it allowed", c.method, c.path, w.Code)
		}
	}

	refused := []struct{ method, path string }{
		{"GET", "/api/search?library=photos"},
		{"GET", "/api/users"},
		{"GET", "/api/device-tokens"},
		{"POST", "/api/device-tokens"},
		{"GET", "/api/libraries/photos/trash"},
		{"GET", "/api/libraries/photos/events"},
		{"POST", "/api/libraries/photos/scan"},
		{"POST", "/api/files/delete"},
		{"POST", "/api/files/organize"},
		{"POST", "/api/files/move"},
		{"GET", "/api/settings"},
	}
	for _, c := range refused {
		w := request(t, h, c.method, c.path, token)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s: got %d, want 403 — an ingest token must not reach it",
				c.method, c.path, w.Code)
		}
	}
}

// A device token must never be able to mint another one, or a leaked
// upload credential escalates into a permanent one.
func TestDeviceTokenCannotMintAnother(t *testing.T) {
	_, h, _, _, token := deviceServer(t)
	w := postJSON(t, h, "/api/device-tokens", token,
		deviceTokenCreateReq{Name: "second", Library: "photos"})
	if w.Code != http.StatusForbidden {
		t.Fatalf("got %d, want 403", w.Code)
	}
}

// Scoped to one library means one library, even though its owner can write
// to both.
func TestDeviceTokenIsScopedToItsLibrary(t *testing.T) {
	_, h, _, _, token := deviceServer(t)

	w := postJSON(t, h, "/api/libraries/vault/uploads", token,
		uploadCreateReq{Filename: "a.jpg", Size: 10})
	if w.Code != http.StatusNotFound && w.Code != http.StatusForbidden {
		t.Errorf("upload to an unscoped library: got %d, want it refused", w.Code)
	}

	w = postJSON(t, h, "/api/libraries/photos/uploads", token,
		uploadCreateReq{Filename: "a.jpg", Size: 10})
	if w.Code != http.StatusCreated {
		t.Fatalf("upload to its own library: got %d: %s", w.Code, w.Body)
	}

	// And it only sees the one library it is for.
	lw := request(t, h, "GET", "/api/libraries", token)
	var libs []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(lw.Body.Bytes(), &libs); err != nil {
		t.Fatalf("%v: %s", err, lw.Body)
	}
	if len(libs) != 1 || libs[0].ID != "photos" {
		t.Errorf("listed %+v, want only photos", libs)
	}
}

// The owner being a global admin must not make the token one.
func TestDeviceTokenOfAnAdminIsNotAdmin(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	lib := config.Library{ID: "photos", Name: "Photos", Path: t.TempDir(), Type: config.MediaTypePhoto}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	hash, _ := db.HashPassword("pw")
	admin := db.User{ID: db.NewID(), Username: "root", PasswordHash: hash, Admin: true, CreatedAt: 1}
	if err := s.CreateUser(ctx, &admin); err != nil {
		t.Fatal(err)
	}
	srv, h := newServer(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { srv.Close() })

	secret, _ := randomSecret()
	tok := db.DeviceToken{ID: db.NewID(), UserID: admin.ID, Library: "photos",
		Scope: db.ScopeIngest, CreatedAt: time.Now().Unix()}
	if err := s.CreateDeviceToken(ctx, tok, secret); err != nil {
		t.Fatal(err)
	}
	token := db.DeviceTokenPrefix + tok.ID + "_" + secret

	if w := request(t, h, "GET", "/api/users", token); w.Code != http.StatusForbidden {
		t.Errorf("an admin's device token reached user management: %d", w.Code)
	}
	// It can still do the one thing it is for.
	if w := postJSON(t, h, "/api/libraries/photos/uploads", token,
		uploadCreateReq{Filename: "a.jpg", Size: 10}); w.Code != http.StatusCreated {
		t.Errorf("upload: got %d: %s", w.Code, w.Body)
	}
}

// A bad secret, an unknown id and an expired token are all just "no".
func TestDeviceTokenRejectsBadCredentials(t *testing.T) {
	_, h, s, u, good := deviceServer(t)
	ctx := context.Background()

	for _, bad := range []string{
		"tcd_",
		"tcd_nope",
		"tcd_" + db.NewID() + "_deadbeef",
		good + "x",
	} {
		if w := request(t, h, "GET", "/api/libraries", bad); w.Code != http.StatusUnauthorized {
			t.Errorf("%q: got %d, want 401", bad, w.Code)
		}
	}

	secret, _ := randomSecret()
	dead := db.DeviceToken{ID: db.NewID(), UserID: u.ID, Library: "photos",
		Scope: db.ScopeIngest, CreatedAt: 1, ExpiresAt: time.Now().Add(-time.Hour).Unix()}
	if err := s.CreateDeviceToken(ctx, dead, secret); err != nil {
		t.Fatal(err)
	}
	expired := db.DeviceTokenPrefix + dead.ID + "_" + secret
	if w := request(t, h, "GET", "/api/libraries", expired); w.Code != http.StatusUnauthorized {
		t.Errorf("expired token: got %d, want 401", w.Code)
	}
}

// The static token's path must be byte-for-byte what it was: the tcd_
// dispatch happens before it, and must not have changed it.
func TestStaticTokenStillWorks(t *testing.T) {
	_, h, _, _, _ := deviceServer(t)
	if w := request(t, h, "GET", "/api/users", "secret"); w.Code != http.StatusOK {
		t.Fatalf("static token lost admin access: %d %s", w.Code, w.Body)
	}
}

// Revoking a user takes their devices with them: a token derives its
// authorization from its owner and must not outlive them.
func TestDeviceTokensDieWithTheirOwner(t *testing.T) {
	_, h, s, u, token := deviceServer(t)
	ctx := context.Background()
	if w := request(t, h, "GET", "/api/libraries", token); w.Code != http.StatusOK {
		t.Fatalf("precondition: token should work, got %d", w.Code)
	}
	if err := s.DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUserDeviceTokens(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if w := request(t, h, "GET", "/api/libraries", token); w.Code != http.StatusUnauthorized {
		t.Errorf("a deleted user's device token still works: %d", w.Code)
	}
}

// last_used is coalesced in memory and written by the sweep, never per
// request — an upload is one PATCH per 8 MiB, and SQLite has one writer.
func TestDeviceTokenLastUsedIsCoalesced(t *testing.T) {
	srv, h, s, _, token := deviceServer(t)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if w := request(t, h, "GET", "/api/libraries", token); w.Code != http.StatusOK {
			t.Fatalf("request %d: %d", i, w.Code)
		}
	}
	id, _, _ := db.ParseDeviceToken(token)
	before, err := s.DeviceToken(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if before.LastUsed != 0 {
		t.Errorf("last_used = %d after requests; it must not be written on the request path", before.LastUsed)
	}

	seen := srv.takeDeviceTokenUses()
	if len(seen) != 1 {
		t.Fatalf("coalesced %d entries, want 1 for 3 requests", len(seen))
	}
	if err := s.TouchDeviceTokens(ctx, seen); err != nil {
		t.Fatal(err)
	}
	after, err := s.DeviceToken(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.LastUsed == 0 {
		t.Error("the flush did not record last_used")
	}
}

// The secret exists once. A listing must never carry it, or the whole
// point of storing a hash is lost.
func TestDeviceTokenListingCarriesNoSecret(t *testing.T) {
	_, h, s, u, _ := deviceServer(t)
	sid, err := loginAs(t, s, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/device-tokens", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	for _, leak := range []string{"hash", "secret", db.DeviceTokenPrefix} {
		if strings.Contains(body, leak) {
			t.Errorf("listing contains %q: %s", leak, body)
		}
	}
}

func loginAs(t *testing.T, s *db.Store, userID string) (string, error) {
	t.Helper()
	sid := db.NewID()
	now := time.Now()
	return sid, s.CreateSession(context.Background(), db.Session{
		ID: sid, UserID: userID, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	})
}

// The server owner has to be able to see every device that can reach their
// libraries — a device needing revocation is usually one its owner lost, so
// "ask each user what is on their phone" is not an answer.
func TestAdminSeesEveryDevice(t *testing.T) {
	_, h, s, u, _ := deviceServer(t)

	w := request(t, h, "GET", "/api/device-tokens/all", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("admin listing: %d %s", w.Code, w.Body)
	}
	var got struct {
		Tokens []struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			Library  string `json:"library"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Tokens) != 1 {
		t.Fatalf("listed %d tokens, want 1", len(got.Tokens))
	}
	// The owner's name, not just an id nobody can put a person to.
	if got.Tokens[0].Username != u.Username {
		t.Errorf("username = %q, want %q", got.Tokens[0].Username, u.Username)
	}
	if got.Tokens[0].Library != "photos" {
		t.Errorf("library = %q, want photos", got.Tokens[0].Library)
	}
	// And no secret material, the same as the per-user listing.
	if strings.Contains(w.Body.String(), "hash") {
		t.Errorf("admin listing leaked hash material: %s", w.Body)
	}

	// A non-admin cannot see the whole server's devices.
	sid, err := loginAs(t, s, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/device-tokens/all", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	rw := httptest.NewRecorder()
	h.ServeHTTP(rw, req)
	if rw.Code != http.StatusForbidden {
		t.Errorf("non-admin reached the server-wide listing: %d", rw.Code)
	}
}

// A device token must not be able to enumerate devices, its own included.
func TestDeviceTokenCannotListDevices(t *testing.T) {
	_, h, _, _, token := deviceServer(t)
	for _, p := range []string{"/api/device-tokens", "/api/device-tokens/all"} {
		if w := request(t, h, "GET", p, token); w.Code != http.StatusForbidden {
			t.Errorf("%s: got %d, want 403", p, w.Code)
		}
	}
}

// last_used has to be current on the page that shows it. The sweep that
// normally writes it runs daily, which is the right cadence for maintenance
// and the wrong one for "is this device still talking to my server".
func TestAdminListingFlushesLastUsed(t *testing.T) {
	_, h, _, _, token := deviceServer(t)
	if w := request(t, h, "GET", "/api/libraries", token); w.Code != http.StatusOK {
		t.Fatalf("precondition: %d", w.Code)
	}
	w := request(t, h, "GET", "/api/device-tokens/all", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("listing: %d %s", w.Code, w.Body)
	}
	var got struct {
		Tokens []struct {
			LastUsed int64 `json:"last_used"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Tokens) != 1 || got.Tokens[0].LastUsed == 0 {
		t.Errorf("last_used not flushed for the listing: %+v", got.Tokens)
	}
}
