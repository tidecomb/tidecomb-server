package server

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// fakeClockLimiter is a limiter whose clock the test moves.
func fakeClockLimiter() (*loginLimiter, *time.Time) {
	l := newLoginLimiter()
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	return l, &now
}

func failN(l *loginLimiter, addr, user string, n int) {
	for i := 0; i < n; i++ {
		l.failed(addr, user)
	}
}

func TestLoginLimiterPerAccount(t *testing.T) {
	l, _ := fakeClockLimiter()
	failN(l, "203.0.113.9", "alice", loginAccountMax)
	if l.allowAccount("203.0.113.9", "alice") {
		t.Fatal("account should be locked from that address")
	}
	// Same household address, another member: unaffected.
	if !l.allowAccount("203.0.113.9", "bob") || !l.allowAddress("203.0.113.9") {
		t.Fatal("another username from the same address must still be allowed")
	}
	// Same account from elsewhere: unaffected (no global username lock).
	if !l.allowAccount("198.51.100.7", "alice") {
		t.Fatal("the same username from another address must still be allowed")
	}
}

func TestLoginLimiterPerAddressStopsSpraying(t *testing.T) {
	l, _ := fakeClockLimiter()
	for i := 0; i < loginAddressMax; i++ {
		l.failed("203.0.113.9", fmt.Sprintf("user%d", i))
	}
	if l.allowAddress("203.0.113.9") {
		t.Fatal("address should be locked after spraying usernames")
	}
	if !l.allowAddress("198.51.100.7") {
		t.Fatal("another address must be unaffected")
	}
}

func TestLoginLimiterWindowSlides(t *testing.T) {
	l, now := fakeClockLimiter()
	failN(l, "203.0.113.9", "alice", loginAccountMax)
	*now = now.Add(loginWindow)
	if !l.allowAccount("203.0.113.9", "alice") {
		t.Fatal("failures older than the window must not count")
	}
}

func TestLoginLimiterSuccessClearsAccountOnly(t *testing.T) {
	l, _ := fakeClockLimiter()
	failN(l, "203.0.113.9", "alice", loginAccountMax-1)
	l.succeeded("203.0.113.9", "alice")
	failN(l, "203.0.113.9", "alice", 1)
	if !l.allowAccount("203.0.113.9", "alice") {
		t.Fatal("success should have reset the account count")
	}
	if got := len(l.byAddress.m[limitKey("203.0.113.9")]); got != loginAccountMax {
		t.Fatalf("address count = %d, want %d (success must not clear it)", got, loginAccountMax)
	}
}

func TestLoginLimiterIPv6CountsPer64(t *testing.T) {
	l, _ := fakeClockLimiter()
	for i := 0; i < loginAccountMax; i++ {
		l.failed(fmt.Sprintf("2001:db8:1:2::%x", i+1), "alice")
	}
	if l.allowAccount("2001:db8:1:2::ffff", "alice") {
		t.Fatal("addresses in one /64 must share a count")
	}
	if !l.allowAccount("2001:db8:1:3::1", "alice") {
		t.Fatal("another /64 must be separate")
	}
}

func TestLoginLimiterBoundedMemory(t *testing.T) {
	l, now := fakeClockLimiter()
	l.maxKeys = 50
	for i := 0; i < 500; i++ {
		l.failed(fmt.Sprintf("10.0.%d.%d", i/250, i%250), "x")
		*now = now.Add(time.Second)
	}
	if len(l.byAccount.m) > l.maxKeys || len(l.byAddress.m) > l.maxKeys {
		t.Fatalf("tables grew past the cap: %d / %d", len(l.byAccount.m), len(l.byAddress.m))
	}
	// The newest key survived eviction; the idlest went.
	if _, ok := l.byAddress.m["10.0.1.249"]; !ok {
		t.Fatal("newest key was evicted")
	}
	if _, ok := l.byAddress.m["10.0.0.0"]; ok {
		t.Fatal("idlest key should have been evicted")
	}
	// Per-key lists are capped too.
	failN(l, "10.9.9.9", "x", 1000)
	if got := len(l.byAccount.m[accountKey("10.9.9.9", "x")]); got != loginAccountMax {
		t.Fatalf("per-key list = %d, want %d", got, loginAccountMax)
	}
	// Expired keys are swept on insert rather than evicting live ones.
	*now = now.Add(loginWindow)
	l.failed("10.8.8.8", "x")
	if len(l.byAddress.m) != 1 {
		t.Fatalf("after the window, want only the new key, have %d", len(l.byAddress.m))
	}
}

// The TC-0183 acceptance case: behind a trusted proxy, ten failed logins
// from one client do not lock out a second client.
func TestLoginLockoutIsPerClientBehindProxy(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	srv.trustedProxies = mustProxies(t, "172.18.0.0/16")
	login := func(client, body string) int {
		r := httptest.NewRequest("POST", "/api/login", bytes.NewReader([]byte(body)))
		r.RemoteAddr = "172.18.0.2:40000" // every request arrives from the tunnel
		r.Header.Set("X-Forwarded-For", client)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	bad := `{"username":"nobody","password":"wrong"}`
	for i := 0; i < loginAccountMax; i++ {
		if code := login("203.0.113.9", bad); code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d, want 401", i+1, code)
		}
	}
	if code := login("203.0.113.9", bad); code != http.StatusTooManyRequests {
		t.Fatalf("eleventh attempt from the same client: got %d, want 429", code)
	}
	if code := login("198.51.100.7", `{"token":"secret"}`); code != http.StatusOK {
		t.Fatalf("second client: got %d, want 200", code)
	}
}
