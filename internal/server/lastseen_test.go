package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// cookieRequest makes one request with a session cookie.
func cookieRequest(t *testing.T, h http.Handler, method, path, sid string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	req.Header.Set("User-Agent", "test-agent")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// sessionLasting stores a session that has left of its life still to run.
func sessionLasting(t *testing.T, s *db.Store, userID string, left time.Duration) string {
	t.Helper()
	sid := db.NewID() + db.NewID()
	now := time.Now()
	if err := s.CreateSession(context.Background(), db.Session{
		ID: sid, UserID: userID, CreatedAt: now, ExpiresAt: now.Add(left),
	}); err != nil {
		t.Fatal(err)
	}
	return sid
}

func expiresIn(t *testing.T, s *db.Store, sid string) time.Duration {
	t.Helper()
	sess, err := s.GetSession(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	return time.Until(sess.ExpiresAt)
}

func TestSessionRenewsAtMostDaily(t *testing.T) {
	_, h, s, u, _ := deviceServer(t)

	fresh := sessionLasting(t, s, u.ID, sessionTTL-time.Hour)
	if w := cookieRequest(t, h, "GET", "/api/libraries", fresh); w.Code != 200 || w.Header().Get("Set-Cookie") != "" {
		t.Errorf("renewed within a day: %d, Set-Cookie %q", w.Code, w.Header().Get("Set-Cookie"))
	}
	if got := expiresIn(t, s, fresh); got > sessionTTL-59*time.Minute {
		t.Errorf("expiry moved to %v within a day of the last renewal", got)
	}

	// One hour left, as a sign-in from before the upgrade might have.
	old := sessionLasting(t, s, u.ID, time.Hour)
	w := cookieRequest(t, h, "GET", "/api/libraries", old)
	if c := w.Header().Get("Set-Cookie"); !strings.Contains(c, "Max-Age=31536000") {
		t.Errorf("renewal cookie = %q", c)
	}
	if got := expiresIn(t, s, old); got < sessionTTL-time.Minute {
		t.Errorf("expiry = %v, want a year", got)
	}
}

func TestSessionCheckResendsCookieOnce(t *testing.T) {
	_, h, s, u, _ := deviceServer(t)
	for _, left := range []time.Duration{time.Hour, sessionTTL} {
		sid := sessionLasting(t, s, u.ID, left)
		w := cookieRequest(t, h, "GET", "/api/session", sid)
		if got := w.Result().Cookies(); len(got) != 1 || got[0].MaxAge < int((sessionTTL-time.Minute).Seconds()) {
			t.Errorf("with %v left: cookies = %v", left, got)
		}
	}
}

func TestIdleSessionIsRefused(t *testing.T) {
	_, h, s, u, _ := deviceServer(t)
	sid := sessionLasting(t, s, u.ID, -time.Minute)
	if w := cookieRequest(t, h, "GET", "/api/session", sid); w.Code != http.StatusUnauthorized {
		t.Errorf("expired session: %d", w.Code)
	}
}

// A session with no account behind it was opened with the static token and
// keeps a fixed life, so that changing a leaked token is eventually enough.
func TestTokenSessionIsNotRenewed(t *testing.T) {
	_, h, s, _, _ := deviceServer(t)
	sid := sessionLasting(t, s, "", time.Hour)
	if w := cookieRequest(t, h, "GET", "/api/libraries", sid); w.Code != 200 {
		t.Fatalf("token session: %d", w.Code)
	}
	if got := expiresIn(t, s, sid); got > time.Hour {
		t.Errorf("token session renewed to %v", got)
	}
}

func TestAPITokenRenewal(t *testing.T) {
	_, h, s, u, _ := deviceServer(t)
	ctx := context.Background()
	soon := time.Now().Add(time.Hour).Unix()
	for _, idle := range []bool{true, false} {
		tok := db.DeviceToken{ID: db.NewID(), UserID: u.ID, Library: "photos",
			Scope: db.ScopeIngest, ExpiresAt: soon, IdleExpiry: idle}
		if err := s.CreateDeviceToken(ctx, tok, "s3cret"); err != nil {
			t.Fatal(err)
		}
		w := request(t, h, "GET", "/api/libraries", db.DeviceTokenPrefix+tok.ID+"_s3cret")
		if w.Code != 200 {
			t.Fatalf("idle=%v: %d %s", idle, w.Code, w.Body)
		}
		got, err := s.DeviceToken(ctx, tok.ID)
		if err != nil {
			t.Fatal(err)
		}
		if renewed := got.ExpiresAt > soon; renewed != idle {
			t.Errorf("idle=%v: renewed=%v", idle, renewed)
		}
	}
}

func TestAdminListsAndRevokesSessions(t *testing.T) {
	_, h, s, u, _ := deviceServer(t)
	sid := sessionLasting(t, s, u.ID, sessionTTL)
	cookieRequest(t, h, "GET", "/api/libraries", sid)

	for _, c := range []struct{ method, path string }{
		{"GET", "/api/sessions/all"}, {"DELETE", "/api/sessions/x"},
	} {
		if w := cookieRequest(t, h, c.method, c.path, sid); w.Code != http.StatusForbidden {
			t.Errorf("non-admin %s %s: %d", c.method, c.path, w.Code)
		}
	}

	w := request(t, h, "GET", "/api/sessions/all", "secret")
	if w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), sid) {
		t.Fatal("the listing carries a session id, which is the credential itself")
	}
	var got struct {
		Sessions []sessionListRow `json:"sessions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Sessions) != 1 || got.Sessions[0].Username != u.Username || got.Sessions[0].LastSeen == 0 {
		t.Fatalf("sessions = %+v", got.Sessions)
	}
	// The listing flushed the account's stamp too.
	if after, err := s.GetUser(context.Background(), u.ID); err != nil || after.LastSeen == 0 {
		t.Errorf("user last_seen not saved: %v", err)
	}

	if w := request(t, h, "DELETE", "/api/sessions/"+got.Sessions[0].PublicID, "secret"); w.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}
	if w := cookieRequest(t, h, "GET", "/api/session", sid); w.Code != http.StatusUnauthorized {
		t.Errorf("revoked session: %d", w.Code)
	}
}

func TestLoginRecordsLastSignIn(t *testing.T) {
	_, h, s, u, _ := deviceServer(t)
	req := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"username":"owner1","password":"pw"}`))
	req.Header.Set("User-Agent", "test-agent")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	after, err := s.GetUser(context.Background(), u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.LastLogin == 0 || after.LastSeen == 0 {
		t.Errorf("last_login=%d last_seen=%d", after.LastLogin, after.LastSeen)
	}
	rows, err := s.ListSessions(context.Background(), time.Now().Unix())
	if err != nil || len(rows) != 1 || rows[0].UserAgent != "test-agent" || rows[0].IP == "" {
		t.Errorf("rows = %+v, %v", rows, err)
	}
}
