package artlookup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultSourceURL is where the server's source is published, named in the
// User-Agent when the caller does not pass its own (an operator running a
// modified build sets the server's source URL, and passes that).
const DefaultSourceURL = "https://github.com/tidecomb/tidecomb-server"

// ErrHostNotAllowed is returned, before any connection is attempted, for a
// request or redirect to a host outside the allow-list, a scheme other than
// https, a port other than 443, or a URL carrying credentials.
var ErrHostNotAllowed = errors.New("artlookup: host not allowed")

// ErrRateLimited is matched (errors.Is) by every RateLimitError: a catalog is
// still refusing requests after the backoff. A run turns it into a clean
// stop, not a failure.
var ErrRateLimited = errors.New("rate limited")

// RateLimitError names the host that kept refusing.
type RateLimitError struct {
	Host string
}

func (e *RateLimitError) Error() string {
	return e.Host + " is refusing requests (rate limit)"
}

func (e *RateLimitError) Is(target error) bool { return target == ErrRateLimited }

// Hosts the package may contact, each with the interval its limiter keeps
// between two requests (TC-0228 Revision §5). A host belongs to one group;
// a group has one limiter for the whole server process.
const (
	groupITunes      = "itunes.apple.com"
	groupMzstatic    = "*.mzstatic.com"
	groupMusicBrainz = "musicbrainz.org"
	groupCAA         = "coverartarchive.org"
	groupArchive     = "archive.org"
)

// Intervals are deliberately not configurable: they are the published
// limits (iTunes about 20 a minute, MusicBrainz one a second) with margin,
// and the limit is per IP, so nothing a caller knows makes a faster pace
// safe.
var intervals = map[string]time.Duration{
	groupITunes:      3 * time.Second,
	groupMzstatic:    1 * time.Second,
	groupMusicBrainz: 1100 * time.Millisecond,
	groupCAA:         1100 * time.Millisecond,
	groupArchive:     1100 * time.Millisecond,
}

// AllowedHosts is the allow-list as people read it: for docs, the Setup
// page and logs. The check itself is hostGroup.
var AllowedHosts = []string{"itunes.apple.com", "*.mzstatic.com", "musicbrainz.org", "coverartarchive.org", "archive.org", "*.archive.org"}

// ImageHosts is the part of the allow-list that serves candidate covers,
// which the browser loads itself: the dashboard's Content-Security-Policy
// has to name them. The Cover Art Archive redirects into archive.org, and a
// CSP applies to every hop, so those are listed too.
var ImageHosts = []string{"*.mzstatic.com", "coverartarchive.org", "archive.org", "*.archive.org"}

// Sent names everything a lookup sends to those hosts, as people read it,
// for the Setup page, the feature page and GET /api/integrations: the
// artist, album and title text of what is looked up, or a release's catalog
// id. Nothing else leaves the server (see the package invariants). Changing
// what is sent changes this list and the docs that quote it.
var Sent = []string{"artist", "album", "title", "catalog_id"}

// hostGroup maps a host to its limiter group; ok is false for any host the
// package may not contact.
func hostGroup(host string) (string, bool) {
	h := strings.ToLower(host)
	switch {
	case h == "itunes.apple.com":
		return groupITunes, true
	case strings.HasSuffix(h, ".mzstatic.com"):
		return groupMzstatic, true
	case h == "musicbrainz.org":
		return groupMusicBrainz, true
	case h == "coverartarchive.org":
		return groupCAA, true
	case h == "archive.org" || strings.HasSuffix(h, ".archive.org"):
		return groupArchive, true
	}
	return "", false
}

// checkURL is the allow-list: https, port 443, no credentials, and a host
// on the list. It returns the host's limiter group.
func checkURL(u *url.URL) (string, error) {
	if u.Scheme != "https" {
		return "", fmt.Errorf("%w: scheme %q (https only)", ErrHostNotAllowed, u.Scheme)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: URL carries credentials", ErrHostNotAllowed)
	}
	if p := u.Port(); p != "" && p != "443" {
		return "", fmt.Errorf("%w: port %s", ErrHostNotAllowed, p)
	}
	g, ok := hostGroup(u.Hostname())
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrHostNotAllowed, u.Hostname())
	}
	return g, nil
}

// clock is time, replaceable in tests.
type clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// limiter hands out request slots at least interval apart. A caller
// reserves the next slot under the lock and sleeps outside it, so callers
// are served in arrival order and a bulk run and a one-file lookup take
// turns rather than racing.
type limiter struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time
}

func (l *limiter) wait(ctx context.Context, clk clock) error {
	l.mu.Lock()
	now := clk.Now()
	at := l.next
	if at.Before(now) {
		at = now
	}
	l.next = at.Add(l.interval)
	l.mu.Unlock()
	return clk.Sleep(ctx, at.Sub(now))
}

// hold keeps the host's next slot at least d away: the backoff after a
// refusal, which every caller of that host then waits out, while other
// hosts carry on.
func (l *limiter) hold(clk clock, d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t := clk.Now().Add(d); t.After(l.next) {
		l.next = t
	}
}

// limits is one limiter per host group plus the clock they run on.
type limits struct {
	clk clock
	by  map[string]*limiter
}

func newLimits(clk clock) *limits {
	l := &limits{clk: clk, by: map[string]*limiter{}}
	for g, d := range intervals {
		l.by[g] = &limiter{interval: d}
	}
	return l
}

// processLimits is the server's: every Client made by New shares it, so the
// published limits hold for the process however many lookups run at once.
var processLimits = newLimits(realClock{})

// Backoff after a refusal (403, 429, 503) when the host sends no
// Retry-After: one wait per entry, then the request fails with a
// RateLimitError. A Retry-After longer than maxRetryAfter stops at once.
var backoffs = []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}

const maxRetryAfter = 120 * time.Second

// Config is what a caller supplies; everything else is fixed.
type Config struct {
	Version   string // the server's version, for the User-Agent; "dev" when empty
	SourceURL string // the server's source, for the User-Agent; DefaultSourceURL when empty

	// Transport replaces the network under the allow-list; nil means the
	// real one. It is for tests in other packages (the server's proof that
	// nothing is sent while lookups are off): the guard still checks every
	// request and redirect before it reaches Transport, and the
	// process-wide limiters still pace it.
	Transport http.RoundTripper
}

// Client makes every request this package sends. Make one with New.
type Client struct {
	ua   string
	http *http.Client
	lim  *limits
}

// New returns a client on the process-wide limiters.
func New(cfg Config) *Client {
	inner := cfg.Transport
	if inner == nil {
		inner = defaultTransport()
	}
	return newClient(cfg, inner, processLimits)
}

// newClient wraps inner in the allow-list transport. Tests pass a fake
// inner transport, which is reached only for allowed requests, and their
// own limits on a fake clock.
func newClient(cfg Config, inner http.RoundTripper, lim *limits) *Client {
	c := &Client{ua: UserAgent(cfg.Version, cfg.SourceURL), lim: lim}
	c.http = &http.Client{
		// No Client.Timeout: it would also count the time spent waiting for
		// the host's slot (a backoff holds it for up to two minutes). Each
		// hop gets hopTimeout from the guard once its slot has come.
		Transport: &guard{inner: inner, ua: c.ua, lim: lim},
		// The transport checks every hop too; this refuses early with a
		// clear message, and bounds the chain.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("artlookup: too many redirects")
			}
			_, err := checkURL(req.URL)
			return err
		},
		// No Jar: no cookie is kept or sent.
	}
	return c
}

// UserAgent is "tidecomb/<version> ( <source URL> )", the form MusicBrainz
// asks for. It names the software, never the server, its owner or a user.
func UserAgent(version, sourceURL string) string {
	if version == "" {
		version = "dev"
	}
	if sourceURL == "" {
		sourceURL = DefaultSourceURL
	}
	return "tidecomb/" + version + " ( " + sourceURL + " )"
}

func defaultTransport() http.RoundTripper {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
	}
}

// guard is the transport every request and every redirect hop passes
// through: refuse what is not allowed before anything reaches the network,
// set the headers this package sends and drop any it does not, then wait for
// the host's slot.
type guard struct {
	inner http.RoundTripper
	ua    string
	lim   *limits
}

func (g *guard) RoundTrip(req *http.Request) (*http.Response, error) {
	group, err := checkURL(req.URL)
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	if req.Method != http.MethodGet {
		return nil, fmt.Errorf("%w: method %s", ErrHostNotAllowed, req.Method)
	}
	out := req.Clone(req.Context())
	accept := req.Header.Get("Accept")
	out.Header = http.Header{}
	out.Header.Set("User-Agent", g.ua)
	if accept != "" {
		out.Header.Set("Accept", accept)
	}
	if err := g.lim.by[group].wait(req.Context(), g.lim.clk); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(req.Context(), hopTimeout)
	resp, err := g.inner.RoundTrip(out.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// hopTimeout bounds one request, from its slot to the end of its body. A
// cover is at most MaxBytes, so a minute is generous.
const hopTimeout = 60 * time.Second

// cancelBody releases the hop's timeout when the body is closed.
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// errNotFound is a 404: the search or id has nothing there.
var errNotFound = errors.New("not found")

// get fetches rawURL and returns at most limit bytes of its body. A
// refusal (403, 429, 503) holds that host's limiter for the backoff and
// retries; still refused after the last step, it returns a RateLimitError.
func (c *Client) get(ctx context.Context, rawURL, accept string, limit int64) ([]byte, error) {
	faults := 0
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		host := resp.Request.URL.Hostname()
		switch resp.StatusCode {
		case http.StatusOK:
			return data, nil
		case http.StatusNotFound:
			return nil, errNotFound
		case http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable:
			d, ok := backoffFor(attempt, resp.Header.Get("Retry-After"), c.lim.clk.Now())
			if !ok {
				return nil, &RateLimitError{Host: host}
			}
			group, _ := hostGroup(host)
			c.lim.by[group].hold(c.lim.clk, d)
		case http.StatusInternalServerError, http.StatusBadGateway, http.StatusGatewayTimeout:
			if faults >= len(serverRetries) {
				return nil, &StatusError{Host: host, Code: resp.StatusCode}
			}
			group, _ := hostGroup(host)
			c.lim.by[group].hold(c.lim.clk, serverRetries[faults])
			faults++
			attempt-- // not a refusal: the rate-limit backoff is untouched
		default:
			return nil, &StatusError{Host: host, Code: resp.StatusCode}
		}
	}
}

// backoffFor is the wait before retry attempt+1: the host's Retry-After
// (seconds or an HTTP date) when it sends one, else the next step of
// backoffs. ok is false when the run should stop instead: the steps are
// used up, or the host asks for longer than maxRetryAfter.
func backoffFor(attempt int, retryAfter string, now time.Time) (time.Duration, bool) {
	if attempt >= len(backoffs) {
		return 0, false
	}
	if retryAfter = strings.TrimSpace(retryAfter); retryAfter != "" {
		var d time.Duration
		if n, err := strconv.Atoi(retryAfter); err == nil {
			d = time.Duration(n) * time.Second
		} else if t, err := http.ParseTime(retryAfter); err == nil {
			d = t.Sub(now)
		} else {
			return backoffs[attempt], true
		}
		if d > maxRetryAfter {
			return 0, false
		}
		if d < time.Second {
			d = time.Second
		}
		return d, true
	}
	return backoffs[attempt], true
}
