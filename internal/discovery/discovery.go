package discovery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/brutella/dnssd"
	dnssdlog "github.com/brutella/dnssd/log"
)

const (
	// ServiceType is the DNS-SD service type clients browse for. It is part of
	// the client contract (media-manager-android browses exactly this string) —
	// changing it silently breaks discovery on every shipped client.
	ServiceType = "_tidecomb._tcp"

	// Domain is the multicast DNS domain. Everything here is link-local.
	Domain = "local"

	// maxInstanceBytes is the DNS label limit from RFC 6763 §4.1.1. The name is
	// UTF-8 and human-readable, but it still has to fit in one label.
	maxInstanceBytes = 63

	// fallbackInstance is used when the host name is empty or degenerates to
	// nothing after sanitisation — an unnamed service is worse than a generic one.
	fallbackInstance = "tidecomb"

	// hostSuffix namespaces the host record we publish so it cannot collide
	// with the one the system responder already owns. See HostLabel.
	hostSuffix = "-tidecomb"
)

// Options configures a single advertisement.
type Options struct {
	// Instance is the human-readable service name shown in client pickers.
	// Pass InstanceName(hostname); empty falls back to a generic name.
	Instance string

	// Host is the DNS label to publish address records under. Pass
	// HostLabel(hostname); empty is a bug that renames the user's machine, so
	// Advertise derives one rather than letting the library default apply.
	Host string

	// Port is the TCP port the server actually listens on. Resolve it from the
	// bound listener rather than the --addr string, so that :0 advertises the
	// port the kernel assigned instead of literal zero.
	Port int

	// TXT carries the key/value hints from TXT(). Clients must treat these as
	// hints only and still confirm via GET /api/version.
	TXT map[string]string
}

// TXT builds the advertised TXT record. Clients read these to construct a base
// URL before the first request, but the record is unauthenticated and trivially
// spoofed on a hostile network, so it is a hint and never a trust decision: the
// client still calls GET /api/version and checks service == "tidecomb".
func TXT(apiVersion string) map[string]string {
	return map[string]string{
		"api":   apiVersion, // API contract version (server.APIVersion)
		"path":  "/api",     // base path for the JSON API
		"proto": "http",     // no built-in TLS; a reverse proxy terminates it
	}
}

// InstanceName derives the advertised instance name from a system host name.
//
// os.Hostname reports a fully-qualified name on macOS ("studio.local"), and the
// ".local" is pure noise once the record is already scoped to the local domain.
// Control characters are stripped because they would corrupt the record, and
// the result is truncated at a rune boundary to the 63-byte label limit.
func InstanceName(host string) string {
	name := strings.TrimSuffix(host, ".")
	// Longest first: ".home.arpa" must be tested before ".home", or a name in
	// the home.arpa domain would keep a stray ".arpa".
	for _, suffix := range []string{".home.arpa", ".local", ".lan", ".home"} {
		if trimmed := strings.TrimSuffix(name, suffix); trimmed != name {
			name = trimmed
			break
		}
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" {
		return fallbackInstance
	}
	return truncateBytes(name, maxInstanceBytes)
}

// HostLabel derives the host name this responder publishes A records for.
//
// It must NOT be the machine's own host name. The system responder (mDNSResponder
// on macOS, Avahi on Linux) has already claimed "<hostname>.local", and a second
// responder probing for the same record is a conflict: the loser renames itself,
// so simply running `tidecomb serve --announce` renames the user's machine to
// "hostname-2" — persistently, in the system configuration. Publishing under a
// namespaced label sidesteps the collision entirely; the SRV record points here
// and clients resolve it to the same addresses either way.
//
// The result is a DNS label: lowercase alphanumerics and dashes only, since
// unlike the instance name this one is a real host name.
func HostLabel(host string) string {
	base := strings.ToLower(InstanceName(host))

	var b strings.Builder
	lastDash := false
	for _, r := range base {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		default:
			// Collapse any run of punctuation/spaces into a single dash.
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	label := strings.Trim(b.String(), "-")
	if label == "" {
		label = fallbackInstance
	}
	// Leave room for the suffix inside the 63-byte label limit.
	label = truncateBytes(label, maxInstanceBytes-len(hostSuffix))
	return strings.Trim(label, "-") + hostSuffix
}

// truncateBytes shortens s to at most max bytes without splitting a rune —
// a half-written multi-byte character is not valid UTF-8, and the record
// requires UTF-8.
func truncateBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for i := max; i > 0; i-- {
		if utf8.RuneStart(s[i]) {
			return s[:i]
		}
	}
	return s[:max]
}

// advertisement is the live registration handle returned by Advertise.
type advertisement struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// Close withdraws the advertisement and waits for the responder to stop.
//
// Waiting matters: the responder sends goodbye packets on the way out, and
// without them the service lingers in client caches for minutes after the
// process exits, offering users a server that is no longer listening.
func (a *advertisement) Close() error {
	a.cancel()
	<-a.done
	return a.err
}

// Advertise publishes the server on the local network and returns a handle that
// withdraws it. The responder runs in the background until Close.
//
// Callers should treat a failure here as non-fatal: mDNS is unavailable on
// plenty of legitimate networks (multicast-isolated APs, bridged containers),
// and the server is still perfectly usable via a typed-in address.
func Advertise(o Options) (io.Closer, error) {
	if o.Port <= 0 {
		return nil, fmt.Errorf("discovery: invalid port %d", o.Port)
	}
	// The library logs INFO chatter (including "unable to wait for link
	// updates" on every non-Linux host) straight to stdout, which this CLI
	// keeps clean. Anything the operator needs to know, we print ourselves.
	dnssdlog.Info.Disable()
	dnssdlog.Debug.Disable()
	instance := o.Instance
	if instance == "" {
		instance = fallbackInstance
	}
	// Never leave Host empty: the library would fall back to the system host
	// name and fight the OS responder for it.
	host := o.Host
	if host == "" {
		host = HostLabel(instance)
	}

	svc, err := dnssd.NewService(dnssd.Config{
		Name:   instance,
		Type:   ServiceType,
		Domain: Domain,
		Host:   host,
		Port:   o.Port,
		Text:   o.TXT,
	})
	if err != nil {
		return nil, fmt.Errorf("discovery: building service: %w", err)
	}

	responder, err := dnssd.NewResponder()
	if err != nil {
		return nil, fmt.Errorf("discovery: creating responder: %w", err)
	}
	if _, err := responder.Add(svc); err != nil {
		return nil, fmt.Errorf("discovery: registering %s: %w", ServiceType, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ad := &advertisement{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(ad.done)
		// Respond blocks until the context is cancelled; that cancellation is
		// the normal shutdown path, so it is not an error worth reporting.
		if err := responder.Respond(ctx); err != nil && !errors.Is(err, context.Canceled) {
			ad.err = err
		}
	}()
	return ad, nil
}
