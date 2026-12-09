package artlookup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeClock advances only when slept on, and records when each sleep ended.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d > 0 {
		c.sleeps = append(c.sleeps, d)
		// Several callers may reserve slots from the same "now"; time only
		// moves forward.
		if t := c.now.Add(d); t.After(c.now) {
			c.now = t
		}
	}
	return ctx.Err()
}

// hit is one request that reached the fake network.
type hit struct {
	At  time.Time
	Req *http.Request
}

// fakeNet stands in for the network below the guard: requests are served
// by a handler per host, in memory. Only requests the guard let through
// ever arrive here.
type fakeNet struct {
	t     *testing.T
	clk   *fakeClock
	mu    sync.Mutex
	hosts map[string]http.Handler
	hits  []hit
}

func (n *fakeNet) RoundTrip(req *http.Request) (*http.Response, error) {
	n.mu.Lock()
	n.hits = append(n.hits, hit{At: n.clk.Now(), Req: req})
	h := n.hosts[req.URL.Hostname()]
	n.mu.Unlock()
	if h == nil {
		n.t.Errorf("fake network: no handler for %s", req.URL)
		h = http.NotFoundHandler()
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func (n *fakeNet) hitsTo(host string) []hit {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []hit
	for _, h := range n.hits {
		if h.Req.URL.Hostname() == host {
			out = append(out, h)
		}
	}
	return out
}

func (n *fakeNet) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.hits)
}

// newTestClient returns a client whose network is n, on a fresh fake clock
// and fresh limiters (never processLimits).
func newTestClient(t *testing.T, hosts map[string]http.Handler) (*Client, *fakeNet, *fakeClock) {
	t.Helper()
	clk := newFakeClock()
	n := &fakeNet{t: t, clk: clk, hosts: hosts}
	return newClient(Config{Version: "1.2.3"}, n, newLimits(clk)), n, clk
}
