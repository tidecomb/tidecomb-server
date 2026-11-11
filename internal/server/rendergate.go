package server

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/metrics"
)

// renderGate bounds short, per-request renders — a cold /thumb, /view or
// /full, a /jpeg conversion, subtitle extraction, a thumbnail-picker preview
// — which until TC-0183 stage 3 had no limit at all (TC-0182 finding 7):
// ten requests for one image cost ten ffmpeg runs, and one account could
// keep every core busy.
//
// It is one counting semaphore with two additions, and deliberately nothing
// more (the stage's "simpler limit"):
//
//   - a per-user share (capacity/2, at least 1), so one account cannot hold
//     every slot and starve the household; the key is the real caller, never
//     an impersonated one (gateKey);
//   - de-duplication (do): concurrent requests for the same output wait for
//     the first one's render instead of running their own.
//
// A request waits up to renderWait for a slot, because a grid of thumbnails
// should queue rather than fail; past that it is 503 with Retry-After, which
// every client now waits out (TC-0183). Cached output never reaches the gate:
// callers check the cache first and only a miss acquires.
//
// Long ffmpeg runs (transcoded downloads, the HLS fallback) are not here;
// they share the --transcode-sessions budget (fallbacks, hlsstream.go). The
// hover-preview, keyframe and waveform semaphores predate this and stay as
// they are.
type renderGate struct {
	mu       sync.Mutex
	capacity int
	perUser  int
	inUse    int
	byUser   map[string]int
	// freed is closed and replaced whenever a slot is released, waking every
	// waiter to re-check.
	freed    chan struct{}
	inflight map[string]*renderCall
	metrics  *metrics.Registry
}

type renderCall struct {
	done chan struct{}
	err  error
}

// renderWait is how long a request waits for a slot before 503.
var renderWait = 2 * time.Second // a var only so tests can shorten it

// renderRetryAfter is the Retry-After (seconds) sent with that 503.
const renderRetryAfter = "2"

// errRenderBusy is returned when no slot freed within the wait.
var errRenderBusy = errors.New("the server is busy rendering; try again shortly")

func newRenderGate(capacity int, m *metrics.Registry) *renderGate {
	if capacity < 1 {
		capacity = 1
	}
	perUser := capacity / 2
	if perUser < 1 {
		perUser = 1
	}
	return &renderGate{
		capacity: capacity, perUser: perUser,
		byUser: map[string]int{}, freed: make(chan struct{}),
		inflight: map[string]*renderCall{}, metrics: m,
	}
}

// acquire takes a slot for who, waiting up to wait for one to free. It
// returns errRenderBusy when none did, or ctx's error if the caller left.
// release is safe to call more than once.
func (g *renderGate) acquire(ctx context.Context, who string, wait time.Duration) (release func(), err error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		g.mu.Lock()
		if g.inUse < g.capacity && g.byUser[who] < g.perUser {
			g.inUse++
			g.byUser[who]++
			g.mu.Unlock()
			var once sync.Once
			return func() { once.Do(func() { g.release(who) }) }, nil
		}
		freed := g.freed
		g.mu.Unlock()
		select {
		case <-freed:
		case <-timer.C:
			if g.metrics != nil {
				g.metrics.WorkRejected(metrics.WorkRender)
			}
			return nil, errRenderBusy
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (g *renderGate) release(who string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inUse--
	if g.byUser[who]--; g.byUser[who] <= 0 {
		delete(g.byUser, who)
	}
	close(g.freed)
	g.freed = make(chan struct{})
}

// do runs fn once per key at a time: a caller arriving while fn runs for
// the same key waits for that run and gets its error, rather than running
// its own. A caller that leaves (ctx done) stops waiting; the run it was
// waiting on carries on, so its output is still cached for the next request.
func (g *renderGate) do(ctx context.Context, key string, fn func() error) error {
	g.mu.Lock()
	if c, ok := g.inflight[key]; ok {
		g.mu.Unlock()
		select {
		case <-c.done:
			return c.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c := &renderCall{done: make(chan struct{})}
	g.inflight[key] = c
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.inflight, key)
		g.mu.Unlock()
		close(c.done)
	}()
	c.err = fn()
	return c.err
}

// gateKey is who a render is charged to: the real caller, so an admin
// viewing as someone else spends their own share, not that user's.
func gateKey(id identity) string {
	switch {
	case id.impersonated:
		return "u:" + id.realUsername
	case id.userID != "":
		return "u:" + id.userID
	case id.tokenID != "":
		return "d:" + id.tokenID
	default:
		return "t:" // the static token, or open loopback mode
	}
}

// renderBusy reports whether err means "no slot" (or the caller gave up
// waiting), and if so writes the 503 every client waits out.
func renderBusy(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, errRenderBusy) && !errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	w.Header().Set("Retry-After", renderRetryAfter)
	jsonError(w, http.StatusServiceUnavailable, errRenderBusy.Error())
	return true
}
