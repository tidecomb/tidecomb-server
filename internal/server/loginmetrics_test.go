package server

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// TestLoginAttemptsCountedAndLockoutLoggedOnce: every sign-in lands in
// tidecomb_login_attempts_total by result, and reaching the per-account
// limit is logged once (not per refused attempt), naming the client address
// but never the username (TC-0183).
func TestLoginAttemptsCountedAndLockoutLoggedOnce(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	store := mtest.Store(t)
	srv, h := newServer(Options{Store: store, Token: "secret", MetricsToken: "scrapeme", ThumbDir: t.TempDir()})
	hash, err := db.HashPassword("passphrase1")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateUser(context.Background(), &db.User{ID: db.NewID(), Username: "zelda", PasswordHash: hash, CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	login := func(pw string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/api/login",
			strings.NewReader(`{"username":"zelda","password":"`+pw+`"}`)))
		return w.Code
	}

	if c := login("passphrase1"); c != http.StatusOK {
		t.Fatalf("right password: %d", c)
	}
	for i := 0; i < loginAccountMax; i++ {
		if c := login("wrong-guess"); c != http.StatusUnauthorized {
			t.Fatalf("guess %d: %d", i, c)
		}
	}
	for i := 0; i < 3; i++ {
		if c := login("wrong-guess"); c != http.StatusTooManyRequests {
			t.Fatalf("over the limit: %d", c)
		}
	}

	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer scrapeme")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	out := w.Body.String()
	for _, want := range []string{
		`tidecomb_login_attempts_total{result="ok"} 1`,
		`tidecomb_login_attempts_total{result="bad_credentials"} 10`,
		`tidecomb_login_attempts_total{result="rate_limited"} 3`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in:\n%s", want, filterLines(out, "tidecomb_login"))
		}
	}
	if strings.Contains(out, "zelda") {
		t.Error("a username reached the metrics")
	}

	if n := strings.Count(logs.String(), "login rate limit reached"); n != 1 {
		t.Errorf("lockout logged %d times, want once:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "client=192.0.2.1") {
		t.Errorf("lockout line does not name the client address:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "zelda") || strings.Contains(logs.String(), "wrong-guess") {
		t.Errorf("username or password in the log:\n%s", logs.String())
	}
}

// TestLimiterReportsReachingTheLimitOnce: failed() says "reached" exactly
// on the attempt that hits each limit.
func TestLimiterReportsReachingTheLimitOnce(t *testing.T) {
	l := newLoginLimiter()
	accountHits, addressHits := 0, 0
	for i := 0; i < loginAccountMax+5; i++ {
		acct, addr := l.failed("198.51.100.7", "user")
		if acct {
			accountHits++
			if i != loginAccountMax-1 {
				t.Errorf("account limit reported at attempt %d, want %d", i, loginAccountMax-1)
			}
		}
		if addr {
			addressHits++
		}
	}
	if accountHits != 1 || addressHits != 0 {
		t.Fatalf("account reached %d times, address %d; want 1 and 0", accountHits, addressHits)
	}
	// Spread over other usernames, the per-address limit trips once too.
	for i := 0; i < loginAddressMax; i++ {
		if _, addr := l.failed("198.51.100.7", "other"+string(rune('a'+i%26))+string(rune('a'+i/26))); addr {
			addressHits++
		}
	}
	if addressHits != 1 {
		t.Fatalf("address limit reached %d times, want 1", addressHits)
	}
}

func filterLines(s, prefix string) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, prefix) {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}
