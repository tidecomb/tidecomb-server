package artlookup

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestCheckURL(t *testing.T) {
	allowed := []string{
		"https://itunes.apple.com/search?term=x",
		"https://is1-ssl.mzstatic.com/image/thumb/a/600x600bb.jpg",
		"https://musicbrainz.org/ws/2/release-group/",
		"https://coverartarchive.org/release-group/x",
		"https://archive.org/download/x/y.jpg",
		"https://ia800100.us.archive.org/x.jpg",
		"https://ITUNES.APPLE.COM:443/lookup?id=1",
	}
	for _, s := range allowed {
		u, _ := url.Parse(s)
		if _, err := checkURL(u); err != nil {
			t.Errorf("%s refused: %v", s, err)
		}
	}
	refused := []string{
		"http://itunes.apple.com/search",          // not https
		"https://itunes.apple.com:8443/search",    // other port
		"https://user:pw@musicbrainz.org/ws/2/",   // credentials
		"https://example.com/",                    // not listed
		"https://apple.com/",                      // parent of a listed host
		"https://mzstatic.com/x.jpg",              // only subdomains are listed
		"https://evilarchive.org/x.jpg",           // suffix without the dot
		"https://archive.org.example.com/x.jpg",   // listed name as a prefix
		"https://musicbrainz.org.example.com/ws/", // ditto
		"https://127.0.0.1/",
		"ftp://archive.org/x",
	}
	for _, s := range refused {
		u, _ := url.Parse(s)
		if _, err := checkURL(u); !errors.Is(err, ErrHostNotAllowed) {
			t.Errorf("%s: err = %v, want ErrHostNotAllowed", s, err)
		}
	}
}

func TestDisallowedHostRefusedBeforeAnyConnection(t *testing.T) {
	c, n, _ := newTestClient(t, nil)
	for _, u := range []string{"https://example.com/x", "http://itunes.apple.com/search", "https://127.0.0.1:8080/"} {
		if _, err := c.get(context.Background(), u, "", 1<<10); !errors.Is(err, ErrHostNotAllowed) {
			t.Errorf("%s: err = %v, want ErrHostNotAllowed", u, err)
		}
	}
	if _, err := c.Picture(context.Background(), "https://images.example.net/cover.jpg"); !errors.Is(err, ErrHostNotAllowed) {
		t.Errorf("picture from an unlisted host: err = %v", err)
	}
	if n.count() != 0 {
		t.Errorf("%d requests reached the network, want 0", n.count())
	}
}

func TestRedirectToDisallowedHostRefused(t *testing.T) {
	c, n, _ := newTestClient(t, map[string]http.Handler{
		"coverartarchive.org": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/away":
				http.Redirect(w, r, "https://tracker.example.com/collect", http.StatusTemporaryRedirect)
			case "/downgrade":
				http.Redirect(w, r, "http://archive.org/x.json", http.StatusFound)
			case "/ok":
				http.Redirect(w, r, "https://ia600.us.archive.org/x.json", http.StatusTemporaryRedirect)
			}
		}),
		"ia600.us.archive.org": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		}),
	})
	for _, path := range []string{"/away", "/downgrade"} {
		if _, err := c.get(context.Background(), "https://coverartarchive.org"+path, "", 1<<10); !errors.Is(err, ErrHostNotAllowed) {
			t.Errorf("%s: err = %v, want ErrHostNotAllowed", path, err)
		}
	}
	if got := len(n.hitsTo("tracker.example.com")) + len(n.hitsTo("archive.org")); got != 0 {
		t.Errorf("a refused redirect reached the network %d times", got)
	}
	if _, err := c.get(context.Background(), "https://coverartarchive.org/ok", "", 1<<10); err != nil {
		t.Errorf("redirect between allowed hosts: %v", err)
	}
	if len(n.hitsTo("ia600.us.archive.org")) != 1 {
		t.Error("allowed redirect not followed")
	}
}

func TestHeadersSent(t *testing.T) {
	c, n, _ := newTestClient(t, map[string]http.Handler{
		"musicbrainz.org": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://coverartarchive.org/next", http.StatusFound)
		}),
		"coverartarchive.org": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		}),
	})
	if err := c.getJSON(context.Background(), "https://musicbrainz.org/ws/2/x", &struct{}{}); err != nil {
		t.Fatal(err)
	}
	for _, h := range n.hits {
		want := "tidecomb/1.2.3 ( https://github.com/tidecomb/tidecomb-server )"
		if ua := h.Req.Header.Get("User-Agent"); ua != want {
			t.Errorf("%s: User-Agent = %q, want %q", h.Req.URL, ua, want)
		}
		for k := range h.Req.Header {
			if k != "User-Agent" && k != "Accept" {
				t.Errorf("%s: header %s sent", h.Req.URL, k)
			}
		}
	}
	if UserAgent("", "") != "tidecomb/dev ( https://github.com/tidecomb/tidecomb-server )" {
		t.Errorf("default User-Agent = %q", UserAgent("", ""))
	}
}

func okJSON(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"results":[]}`)) }

func TestRequestsSpacedPerHost(t *testing.T) {
	c, n, _ := newTestClient(t, map[string]http.Handler{
		"itunes.apple.com":    http.HandlerFunc(okJSON),
		"musicbrainz.org":     http.HandlerFunc(okJSON),
		"coverartarchive.org": http.HandlerFunc(okJSON),
	})
	ctx := context.Background()
	// A bulk run's iTunes requests with a one-file lookup's interleaved,
	// plus MusicBrainz and the Cover Art Archive in between.
	for i := 0; i < 5; i++ {
		for _, u := range []string{"https://itunes.apple.com/search", "https://musicbrainz.org/ws/2/x", "https://itunes.apple.com/lookup", "https://coverartarchive.org/x"} {
			if _, err := c.get(ctx, u, "", 1<<10); err != nil {
				t.Fatal(err)
			}
		}
	}
	for host, min := range map[string]time.Duration{
		"itunes.apple.com": 3 * time.Second, "musicbrainz.org": 1100 * time.Millisecond, "coverartarchive.org": 1100 * time.Millisecond,
	} {
		hits := n.hitsTo(host)
		if len(hits) < 5 {
			t.Fatalf("%s: %d hits", host, len(hits))
		}
		for i := 1; i < len(hits); i++ {
			if d := hits[i].At.Sub(hits[i-1].At); d < min {
				t.Errorf("%s: requests %d and %d only %v apart, want >= %v", host, i-1, i, d, min)
			}
		}
	}
}

func TestBackoffThenRateLimited(t *testing.T) {
	refuse := 100
	c, n, _ := newTestClient(t, map[string]http.Handler{
		"itunes.apple.com": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if refuse > 0 {
				refuse--
				w.WriteHeader(http.StatusForbidden) // iTunes' way of saying 429
				return
			}
			okJSON(w, r)
		}),
		"musicbrainz.org": http.HandlerFunc(okJSON),
	})
	ctx := context.Background()
	_, err := c.get(ctx, "https://itunes.apple.com/search", "", 1<<10)
	var rl *RateLimitError
	if !errors.Is(err, ErrRateLimited) || !errors.As(err, &rl) || rl.Host != "itunes.apple.com" {
		t.Fatalf("err = %v, want a RateLimitError for itunes.apple.com", err)
	}
	if got := len(n.hitsTo("itunes.apple.com")); got != 4 {
		t.Errorf("attempts = %d, want 4 (first + three after backoff)", got)
	}
	hits := n.hitsTo("itunes.apple.com")
	for i, want := range []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second} {
		if d := hits[i+1].At.Sub(hits[i].At); d != want {
			t.Errorf("wait before attempt %d = %v, want %v", i+2, d, want)
		}
	}

	// Two refusals, then success: the request succeeds.
	refuse = 2
	if _, err := c.get(ctx, "https://itunes.apple.com/search", "", 1<<10); err != nil {
		t.Errorf("recovering host: %v", err)
	}
}

func TestBackoffHoldsOnlyThatHost(t *testing.T) {
	clk := newFakeClock()
	l := newLimits(clk)
	ctx := context.Background()
	l.by[groupITunes].hold(clk, 30*time.Second)
	start := clk.Now()
	if err := l.by[groupMusicBrainz].wait(ctx, clk); err != nil || clk.Now() != start {
		t.Errorf("musicbrainz waited %v for an iTunes backoff", clk.Now().Sub(start))
	}
	if err := l.by[groupITunes].wait(ctx, clk); err != nil || clk.Now().Sub(start) != 30*time.Second {
		t.Errorf("itunes waited %v, want the 30 s hold", clk.Now().Sub(start))
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		attempt int
		header  string
		want    time.Duration
		ok      bool
	}{
		{0, "", 30 * time.Second, true},
		{1, "", 60 * time.Second, true},
		{2, "", 120 * time.Second, true},
		{3, "", 0, false},
		{0, "5", 5 * time.Second, true},
		{0, "0", time.Second, true},
		{0, now.Add(45 * time.Second).Format(http.TimeFormat), 45 * time.Second, true},
		{0, "3600", 0, false}, // asks for longer than we wait: stop now
		{0, "soon", 30 * time.Second, true},
		{3, "5", 0, false},
	}
	for _, tc := range cases {
		d, ok := backoffFor(tc.attempt, tc.header, now)
		if d != tc.want || ok != tc.ok {
			t.Errorf("backoffFor(%d, %q) = %v %v, want %v %v", tc.attempt, tc.header, d, ok, tc.want, tc.ok)
		}
	}

	refuse := true
	c, n, _ := newTestClient(t, map[string]http.Handler{
		"musicbrainz.org": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if refuse {
				refuse = false
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			okJSON(w, r)
		}),
	})
	if _, err := c.get(context.Background(), "https://musicbrainz.org/x", "", 1<<10); err != nil {
		t.Fatal(err)
	}
	hits := n.hitsTo("musicbrainz.org")
	if d := hits[1].At.Sub(hits[0].At); d != 7*time.Second {
		t.Errorf("Retry-After 7: waited %v", d)
	}
}

func TestProcessLimitsShared(t *testing.T) {
	a, b := New(Config{}), New(Config{Version: "x"})
	if a.lim != processLimits || b.lim != processLimits {
		t.Error("clients from New must share the process-wide limiters")
	}
	for g, d := range intervals {
		if processLimits.by[g].interval != d {
			t.Errorf("%s interval = %v", g, processLimits.by[g].interval)
		}
	}
}

func TestCancelWhileWaiting(t *testing.T) {
	c := newClient(Config{}, &fakeNet{t: t, clk: newFakeClock(), hosts: map[string]http.Handler{"itunes.apple.com": http.HandlerFunc(okJSON)}}, newLimits(realClock{}))
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := c.get(ctx, "https://itunes.apple.com/a", "", 1<<10); err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	start := time.Now()
	if _, err := c.get(ctx, "https://itunes.apple.com/b", "", 1<<10); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("cancel did not interrupt the wait for the host's slot")
	}
}
