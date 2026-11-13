package server

import (
	"net/netip"
	"sync"
	"time"
)

// Login lockout policy (TC-0183 stage 2).
//
// Two counters, both over a sliding 15-minute window:
//
//   - per (address, username), 10 failures: someone guessing one account
//     is stopped, while a family member behind the same NAT who mistypes
//     their own password locks only themselves out, not the household;
//   - per address, 30 failures across every username: password spraying
//     from one address is stopped, at a level a household never reaches.
//
// There is deliberately no lock on a username from every address: that is
// a lever for anyone who knows a username (they are not secret; the user
// directory lists them) to keep its owner out, the demo reviewer included.
// Slow distributed guessing of one account is left to bcrypt, the password
// policy and the edge's rate limiting.
//
// IPv6 clients are counted per /64, because one host usually owns a whole
// /64 and could otherwise step through it. The tables hold at most
// loginMaxKeys keys each and are swept on insert, so neither is a memory
// lever either; at the cap the key idle longest is evicted.
const (
	loginWindow     = 15 * time.Minute
	loginAccountMax = 10
	loginAddressMax = 30
	loginMaxKeys    = 10000
)

// failureTable is failure times per key, each list at most max long.
type failureTable struct {
	m   map[string][]time.Time
	max int
}

// recent prunes key to the window and returns what is left.
func (t *failureTable) recent(key string, now time.Time, window time.Duration) []time.Time {
	kept := t.m[key][:0]
	for _, ts := range t.m[key] {
		if now.Sub(ts) < window {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(t.m, key)
		return nil
	}
	t.m[key] = kept
	return kept
}

// add records a failure for key and reports whether that was the one that
// brought key to its limit: true once per crossing, since a key at its limit
// is refused before any further failure is recorded.
func (t *failureTable) add(key string, now time.Time, window time.Duration, maxKeys int) (reached bool) {
	list := t.recent(key, now, window)
	before := len(list)
	if list == nil && len(t.m) >= maxKeys {
		for k := range t.m {
			t.recent(k, now, window)
		}
		if len(t.m) >= maxKeys {
			t.evictIdlest()
		}
	}
	list = append(list, now)
	if len(list) > t.max {
		list = list[len(list)-t.max:]
	}
	t.m[key] = list
	return before < t.max && len(list) >= t.max
}

// evictIdlest drops the key whose latest failure is oldest.
func (t *failureTable) evictIdlest() {
	var oldestKey string
	var oldest time.Time
	for k, list := range t.m {
		last := list[len(list)-1]
		if oldestKey == "" || last.Before(oldest) {
			oldestKey, oldest = k, last
		}
	}
	delete(t.m, oldestKey)
}

// loginLimiter counts failed logins; see the policy above.
type loginLimiter struct {
	mu        sync.Mutex
	now       func() time.Time
	window    time.Duration
	maxKeys   int
	byAccount failureTable
	byAddress failureTable
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{
		now:       time.Now,
		window:    loginWindow,
		maxKeys:   loginMaxKeys,
		byAccount: failureTable{m: make(map[string][]time.Time), max: loginAccountMax},
		byAddress: failureTable{m: make(map[string][]time.Time), max: loginAddressMax},
	}
}

// limitKey is the address as counted: IPv6 by its /64.
func limitKey(addr string) string {
	a, err := netip.ParseAddr(addr)
	if err != nil || !a.Is6() {
		return addr
	}
	p, _ := a.Prefix(64)
	return p.String()
}

func accountKey(addr, username string) string {
	return limitKey(addr) + "\x00" + username
}

// allowAddress is checked before the request body is read.
func (l *loginLimiter) allowAddress(addr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.byAddress.recent(limitKey(addr), l.now(), l.window)) < l.byAddress.max
}

// allowAccount is checked once the username is known, before the password
// is.
func (l *loginLimiter) allowAccount(addr, username string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.byAccount.recent(accountKey(addr, username), l.now(), l.window)) < l.byAccount.max
}

// failed records one failed attempt against both counters, and reports
// which of them this attempt brought to its limit (each true once per
// crossing), so the caller can log the moment a lockout starts rather than
// every attempt refused during it.
func (l *loginLimiter) failed(addr, username string) (accountReached, addressReached bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	accountReached = l.byAccount.add(accountKey(addr, username), now, l.window, l.maxKeys)
	addressReached = l.byAddress.add(limitKey(addr), now, l.window, l.maxKeys)
	return accountReached, addressReached
}

// succeeded clears that account's count from that address, so a person who
// mistyped a few times and then got it right starts clean. The address
// count is left alone: a success on one account says nothing about guesses
// against others.
func (l *loginLimiter) succeeded(addr, username string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.byAccount.m, accountKey(addr, username))
}
