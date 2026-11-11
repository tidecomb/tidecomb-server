package server

import (
	"crypto/tls"
	"net/http/httptest"
	"testing"
)

func mustProxies(t *testing.T, s string) trustedProxies {
	t.Helper()
	p, err := ParseTrustedProxies(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestClientIP(t *testing.T) {
	// A Docker bridge for the tunnel container, plus an inner proxy host.
	trusted := "172.18.0.0/16, 10.0.0.5, fd00::/8"
	cases := []struct {
		name    string
		trusted string
		remote  string
		xff     []string // one entry per header line
		want    string
	}{
		{"no proxies: peer, header ignored", "", "198.51.100.7:5000", []string{"203.0.113.9"}, "198.51.100.7"},
		{"untrusted peer spoofing XFF", trusted, "198.51.100.7:5000", []string{"203.0.113.9"}, "198.51.100.7"},
		{"trusted peer, no header", trusted, "172.18.0.2:40000", nil, "172.18.0.2"},
		{"trusted peer, one hop", trusted, "172.18.0.2:40000", []string{"203.0.113.9"}, "203.0.113.9"},
		{"client-injected entry left of the real one is ignored", trusted, "172.18.0.2:40000",
			[]string{"1.2.3.4, 203.0.113.9"}, "203.0.113.9"},
		{"two hops: trusted inner proxy skipped", trusted, "172.18.0.2:40000",
			[]string{"203.0.113.9, 10.0.0.5"}, "203.0.113.9"},
		{"several header lines read as one list", trusted, "172.18.0.2:40000",
			[]string{"1.2.3.4", "203.0.113.9"}, "203.0.113.9"},
		{"all hops trusted: left-most", trusted, "172.18.0.2:40000", []string{"10.0.0.5"}, "10.0.0.5"},
		{"entry with a port", trusted, "172.18.0.2:40000", []string{"203.0.113.9:6123"}, "203.0.113.9"},
		{"malformed right-most: stop at the trusted peer", trusted, "172.18.0.2:40000",
			[]string{"203.0.113.9, not-an-ip"}, "172.18.0.2"},
		{"malformed left of the client is never reached", trusted, "172.18.0.2:40000",
			[]string{"garbage, 203.0.113.9"}, "203.0.113.9"},
		{"IPv6 client through an IPv6 proxy", trusted, "[fd00::2]:40000",
			[]string{"2001:db8::1"}, "2001:db8::1"},
		{"bracketed IPv6 entry with port", trusted, "[fd00::2]:40000",
			[]string{"[2001:db8::1]:443"}, "2001:db8::1"},
		{"IPv4-mapped peer matches an IPv4 CIDR", trusted, "[::ffff:172.18.0.2]:40000",
			[]string{"203.0.113.9"}, "203.0.113.9"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &Server{trustedProxies: mustProxies(t, c.trusted)}
			r := httptest.NewRequest("POST", "/api/login", nil)
			r.RemoteAddr = c.remote
			for _, v := range c.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := s.clientIP(r); got != c.want {
				t.Fatalf("clientIP = %q, want %q", got, c.want)
			}
		})
	}
}

func TestRequestSecure(t *testing.T) {
	trusted := "172.18.0.0/16"
	cases := []struct {
		name    string
		trusted string
		force   bool
		remote  string
		proto   []string
		tls     bool
		want    bool
	}{
		{"plain LAN request", "", false, "192.168.1.20:5000", nil, false, false},
		{"untrusted peer claiming https", trusted, false, "198.51.100.7:5000", []string{"https"}, false, false},
		{"trusted proxy says https", trusted, false, "172.18.0.2:40000", []string{"https"}, false, true},
		{"trusted proxy says http", trusted, false, "172.18.0.2:40000", []string{"http"}, false, false},
		{"right-most value wins", trusted, false, "172.18.0.2:40000", []string{"https, http"}, false, false},
		{"case-insensitive", trusted, false, "172.18.0.2:40000", []string{"HTTPS"}, false, true},
		{"trusted proxy, no header", trusted, false, "172.18.0.2:40000", nil, false, false},
		{"forced by --secure-cookies", "", true, "192.168.1.20:5000", nil, false, true},
		{"direct TLS", "", false, "192.168.1.20:5000", nil, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &Server{trustedProxies: mustProxies(t, c.trusted), secureCookies: c.force}
			r := httptest.NewRequest("POST", "/api/login", nil)
			r.RemoteAddr = c.remote
			for _, v := range c.proto {
				r.Header.Add("X-Forwarded-Proto", v)
			}
			if c.tls {
				r.TLS = &tls.ConnectionState{}
			}
			if got := s.requestSecure(r); got != c.want {
				t.Fatalf("requestSecure = %v, want %v", got, c.want)
			}
		})
	}
}

func TestParseTrustedProxies(t *testing.T) {
	got, err := ParseTrustedProxies(" 172.18.0.1/16,10.0.0.5  fd00::/8 ")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"172.18.0.0/16", "10.0.0.5/32", "fd00::/8"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Fatalf("[%d] = %s, want %s", i, got[i], want[i])
		}
	}
	if p, err := ParseTrustedProxies(""); err != nil || len(p) != 0 {
		t.Fatalf("empty: %v %v", p, err)
	}
	for _, bad := range []string{"172.18.0.0/33", "proxy.local", "10.0.0.0/8,nope"} {
		if _, err := ParseTrustedProxies(bad); err == nil {
			t.Fatalf("%q: want an error", bad)
		}
	}
}
