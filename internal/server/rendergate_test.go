package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func shortWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := renderWait
	renderWait = d
	t.Cleanup(func() { renderWait = old })
}

func TestRenderGateCapacityAndShare(t *testing.T) {
	g := newRenderGate(4, nil) // perUser = 2
	ctx := context.Background()
	a1, err := g.acquire(ctx, "a", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.acquire(ctx, "a", 0); err != nil {
		t.Fatal(err)
	}
	// Past the share, but nobody else is waiting: a lone user gets the
	// capacity rather than leaving it idle.
	a3, err := g.acquire(ctx, "a", 0)
	if err != nil {
		t.Fatalf("lone user past share: %v", err)
	}
	// Another user still gets the slot that is left.
	b1, err := g.acquire(ctx, "b", 0)
	if err != nil {
		t.Fatalf("second user starved: %v", err)
	}
	// Now the whole capacity is held.
	if _, err := g.acquire(ctx, "c", 10*time.Millisecond); !errors.Is(err, errRenderBusy) {
		t.Fatalf("full: got %v, want errRenderBusy", err)
	}
	// Releasing twice must not free two slots.
	a1()
	a1()
	a3()
	b1()
	if g.inUse != 1 || g.byUser["a"] != 1 || g.byUser["b"] != 0 || len(g.waiting) != 0 {
		t.Fatalf("after release: inUse=%d byUser=%v waiting=%v", g.inUse, g.byUser, g.waiting)
	}
}

// TestRenderGateShareBindsUnderContention: a user holding the whole gate
// does not get the next freed slot while another user, below their share,
// is waiting; that user does. Once nobody else waits, the first user may
// go past their share again.
func TestRenderGateShareBindsUnderContention(t *testing.T) {
	g := newRenderGate(4, nil) // perUser = 2
	ctx := context.Background()
	var held []func()
	for i := 0; i < 4; i++ {
		r, err := g.acquire(ctx, "a", 0)
		if err != nil {
			t.Fatalf("lone user slot %d: %v", i, err)
		}
		held = append(held, r)
	}
	type result struct {
		who string
		rel func()
		err error
	}
	got := make(chan result, 2)
	wait := func(who string) {
		r, err := g.acquire(ctx, who, 300*time.Millisecond)
		got <- result{who, r, err}
	}
	go wait("b")
	go wait("a")
	// Both are registered as waiting before a slot frees.
	for deadline := time.Now().Add(time.Second); ; {
		g.mu.Lock()
		n := g.waiting["a"] + g.waiting["b"]
		g.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiters never registered")
		}
		time.Sleep(time.Millisecond)
	}
	held[0]()
	first := <-got
	if first.who != "b" || first.err != nil {
		t.Fatalf("freed slot went to %q (%v); want the waiting second user", first.who, first.err)
	}
	// a is still at 3 > share, and the gate is full again: a's extra
	// request times out rather than taking b's place.
	second := <-got
	if second.who != "a" || !errors.Is(second.err, errRenderBusy) {
		t.Fatalf("over-share waiter: %q %v; want errRenderBusy", second.who, second.err)
	}
	first.rel()
	// b has gone and nobody waits: a may go past its share again.
	r, err := g.acquire(ctx, "a", 0)
	if err != nil {
		t.Fatalf("after contention ended: %v", err)
	}
	r()
	for _, rel := range held[1:] {
		rel()
	}
	if g.inUse != 0 || len(g.byUser) != 0 || len(g.waiting) != 0 {
		t.Fatalf("leak: inUse=%d byUser=%v waiting=%v", g.inUse, g.byUser, g.waiting)
	}
}

func TestRenderGateWaiterGetsFreedSlot(t *testing.T) {
	g := newRenderGate(1, nil)
	hold, _ := g.acquire(context.Background(), "a", 0)
	got := make(chan error, 1)
	go func() {
		release, err := g.acquire(context.Background(), "b", 2*time.Second)
		if release != nil {
			release()
		}
		got <- err
	}()
	time.Sleep(20 * time.Millisecond)
	hold()
	if err := <-got; err != nil {
		t.Fatalf("waiter: %v", err)
	}
}

func TestRenderGateCallerLeavingStopsWaiting(t *testing.T) {
	g := newRenderGate(1, nil)
	hold, _ := g.acquire(context.Background(), "a", 0)
	defer hold()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	start := time.Now()
	if _, err := g.acquire(ctx, "b", 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("cancelled caller kept waiting")
	}
}

func TestRenderGateNoLeakWhenRenderPanics(t *testing.T) {
	g := newRenderGate(1, nil)
	func() {
		defer func() { recover() }()
		_ = g.do(context.Background(), "k", func() error {
			release, _ := g.acquire(context.Background(), "a", 0)
			defer release()
			panic("render blew up")
		})
	}()
	if g.inUse != 0 || len(g.inflight) != 0 {
		t.Fatalf("leaked: inUse=%d inflight=%d", g.inUse, len(g.inflight))
	}
}

func TestRenderGateCollapsesDuplicates(t *testing.T) {
	g := newRenderGate(4, nil)
	var runs atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = g.do(context.Background(), "thumb320-x", func() error {
				runs.Add(1)
				time.Sleep(50 * time.Millisecond)
				return nil
			})
		}()
	}
	close(start)
	wg.Wait()
	if n := runs.Load(); n != 1 {
		t.Fatalf("10 requests for one output ran %d renders, want 1", n)
	}
}

func TestGateKeyChargesTheRealCaller(t *testing.T) {
	if k := gateKey(identity{userID: "target", impersonated: true, realUsername: "admin"}); k != "u:admin" {
		t.Fatalf("impersonating admin charged as %q", k)
	}
	if gateKey(identity{userID: "u1"}) == gateKey(identity{userID: "u2"}) {
		t.Fatal("two users share a key")
	}
}

// fillGate holds every render slot (as distinct users, past the share).
func fillGate(t *testing.T, srv *Server) {
	t.Helper()
	for i := 0; i < srv.renders.capacity; i++ {
		release, err := srv.renders.acquire(context.Background(), fmt.Sprintf("other%d", i), 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
	}
}

func thumbReq(h http.Handler, id string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/api/files/"+id+"/thumb?w=320", nil)
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestColdThumbWithFullGateIs503(t *testing.T) {
	shortWait(t, 50*time.Millisecond)
	srv, h, _, id := newTestServer(t)
	fillGate(t, srv)
	w := thumbReq(h, id)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("got %d Retry-After=%q, want 503 with Retry-After", w.Code, w.Header().Get("Retry-After"))
	}
	assertJSONError(t, w)
}

func TestCachedThumbServedWhileGateFull(t *testing.T) {
	shortWait(t, 50*time.Millisecond)
	srv, h, media, id := newTestServer(t)
	info, err := os.Stat(media)
	if err != nil {
		t.Fatal(err)
	}
	// The cache file serveImage would have written for this request.
	lib, err := srv.library(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(srv.thumbDir, fmt.Sprintf("thumb320-%s-%d-%d-%g.jpg",
		id, info.ModTime().UnixNano(), info.Size(), lib.ThumbSeekSeconds()))
	if err := os.WriteFile(cache, []byte("\xff\xd8cached"), 0o644); err != nil {
		t.Fatal(err)
	}
	fillGate(t, srv)
	if w := thumbReq(h, id); w.Code != http.StatusOK {
		t.Fatalf("cache hit with a full gate: got %d %s, want 200", w.Code, w.Body)
	}
}

func TestFallbackCopySlotsAreSeparateFromEncode(t *testing.T) {
	f := newFallbacks("", 1) // 1 encode slot, copySessionMultiple remux slots
	for i := 0; i < copySessionMultiple; i++ {
		if !f.acquireCopy() {
			t.Fatalf("copy slot %d refused", i)
		}
	}
	if f.acquireCopy() {
		t.Fatal("copy allowance exceeded")
	}
	// A full remux allowance must not block a video re-encode.
	if !f.acquireEncode() {
		t.Fatal("copy downloads starved the encode slot")
	}
	f.releaseCopy()
	if !f.acquireCopy() {
		t.Fatal("released copy slot not reusable")
	}
	if enc, cp := f.counts(); enc != 1 || cp != copySessionMultiple {
		t.Fatalf("counts = %d, %d", enc, cp)
	}
}
