package server

import (
	"fmt"
	"net/http"
	"net/netip"
	"strings"
)

// Trusted reverse proxies (TC-0182 findings 1 and 2).
//
// With no trusted proxies configured (the default) the connection's peer is
// the client and forwarded headers are ignored entirely, which is the only
// safe reading for a server reached directly: anyone can send
// X-Forwarded-For. Only when the peer is inside a configured prefix are
// X-Forwarded-For and X-Forwarded-Proto believed, and then only as far as
// the trusted hops vouch for them.
//
// The rule, and the only one: walk X-Forwarded-For from the right, skipping
// addresses that are themselves trusted proxies; the first untrusted
// address is the client. Proxies append the address they received from, so
// the right-hand end was written by infrastructure and anything a client
// injected sits to its left, never consulted. This is the right answer for
// Caddy, nginx and Traefik, and for a Cloudflare Tunnel too (the edge
// appends the visitor's address to X-Forwarded-For and cloudflared passes
// it on), so CF-Connecting-IP is deliberately not a second rule.

// trustedProxies is the parsed --trusted-proxies list.
type trustedProxies []netip.Prefix

func (t trustedProxies) contains(a netip.Addr) bool {
	for _, p := range t {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// ParseTrustedProxies parses a comma- or space-separated list of CIDRs; a
// bare address is taken as a single host. Empty input is an empty list.
func ParseTrustedProxies(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		if strings.Contains(f, "/") {
			p, err := netip.ParsePrefix(f)
			if err != nil {
				return nil, fmt.Errorf("trusted proxy %q: %w", f, err)
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(f)
		if err != nil {
			return nil, fmt.Errorf("trusted proxy %q: not an address or CIDR", f)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// parseHop reads one address as it appears in RemoteAddr or an
// X-Forwarded-For entry: bare, with a port, or bracketed IPv6 with a port.
// IPv4-mapped IPv6 is unmapped so an IPv4 CIDR matches a dual-stack peer.
func parseHop(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Unmap(), true
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap(), true
	}
	return netip.Addr{}, false
}

// headerList splits every instance of a comma-list header into entries, in
// order (several header lines count as one list joined in order).
func headerList(r *http.Request, name string) []string {
	var out []string
	for _, line := range r.Header.Values(name) {
		out = append(out, strings.Split(line, ",")...)
	}
	return out
}

// clientIP is the address the request came from, by the rule above. It
// feeds the login limiter and any later per-address logic.
func (s *Server) clientIP(r *http.Request) string {
	peer, ok := parseHop(r.RemoteAddr)
	if !ok {
		return r.RemoteAddr
	}
	if !s.trustedProxies.contains(peer) {
		return peer.String()
	}
	client := peer
	hops := headerList(r, "X-Forwarded-For")
	for i := len(hops) - 1; i >= 0; i-- {
		a, ok := parseHop(hops[i])
		if !ok {
			// Only a trusted proxy could have written this far right, so
			// a broken entry is a misconfigured proxy, not an attacker.
			// Stop at the nearest hop already vouched for.
			break
		}
		client = a
		if !s.trustedProxies.contains(a) {
			break
		}
	}
	return client.String()
}

// requestSecure reports whether the client reached us over HTTPS: forced by
// --secure-cookies, a direct TLS connection, or a trusted proxy saying so in
// X-Forwarded-Proto. The right-most value is the one the nearest (trusted)
// proxy wrote; anything to its left could have come from the client.
func (s *Server) requestSecure(r *http.Request) bool {
	if s.secureCookies || r.TLS != nil {
		return true
	}
	peer, ok := parseHop(r.RemoteAddr)
	if !ok || !s.trustedProxies.contains(peer) {
		return false
	}
	protos := headerList(r, "X-Forwarded-Proto")
	if len(protos) == 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(protos[len(protos)-1]), "https")
}
