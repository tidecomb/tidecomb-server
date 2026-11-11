package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

// loginCookie logs in with the test token from remote, with optional
// X-Forwarded-Proto, and returns the session cookie the server set.
func loginCookie(t *testing.T, h http.Handler, remote, proto string) *http.Cookie {
	t.Helper()
	r := httptest.NewRequest("POST", "/api/login", bytes.NewReader([]byte(`{"token":"secret"}`)))
	r.RemoteAddr = remote
	if proto != "" {
		r.Header.Set("X-Forwarded-Proto", proto)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	t.Fatal("no session cookie set")
	return nil
}

func TestSessionCookieSecure(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	srv.trustedProxies = mustProxies(t, "172.18.0.0/16")

	// Plain HTTP on the LAN keeps working: no Secure, or the browser and
	// the apps would drop the cookie.
	if c := loginCookie(t, h, "192.168.1.20:5000", ""); c.Secure {
		t.Fatal("plain LAN login: cookie must not be Secure")
	}
	// An untrusted client cannot talk its way into a Secure cookie (or out
	// of one) with the header.
	if c := loginCookie(t, h, "198.51.100.7:5000", "https"); c.Secure {
		t.Fatal("untrusted X-Forwarded-Proto must be ignored")
	}
	// Behind the trusted proxy, HTTPS is recognised.
	c := loginCookie(t, h, "172.18.0.2:40000", "https")
	if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
		t.Fatalf("trusted https login: Secure=%v HttpOnly=%v SameSite=%v", c.Secure, c.HttpOnly, c.SameSite)
	}

	// Logout clears with the same attribute, so it replaces the Secure cookie.
	r := httptest.NewRequest("POST", "/api/logout", nil)
	r.RemoteAddr = "172.18.0.2:40000"
	r.Header.Set("X-Forwarded-Proto", "https")
	r.AddCookie(c)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	cleared := w.Result().Cookies()
	if len(cleared) != 1 || !cleared[0].Secure || cleared[0].MaxAge >= 0 {
		t.Fatalf("logout over https: %+v", cleared)
	}
}

func TestSessionCookieSecureForcedByFlag(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	srv.secureCookies = true
	if c := loginCookie(t, h, "192.168.1.20:5000", ""); !c.Secure {
		t.Fatal("--secure-cookies: cookie must be Secure")
	}
}
