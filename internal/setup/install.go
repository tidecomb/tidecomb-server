package setup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Errors Install returns for a request that was wrong before any connection
// was attempted. They are sentinels because the HTTP layer maps each to its
// own status code, and matching on message text is how that goes stale.
var (
	// ErrNoDataDir: nowhere to put anything. A server can genuinely run
	// without a data dir — the test fixtures do — so this is a real state
	// rather than a misconfiguration to panic on.
	ErrNoDataDir = errors.New("setup: no data directory configured")

	// ErrNotDownloadable: the component is real but nothing was pinned for
	// it. A component with no DownloadURL/SHA256 is install-by-hand only,
	// which is a legitimate registry entry, not a broken one.
	ErrNotDownloadable = errors.New("setup: component has no pinned download")
)

// progressInterval is how many bytes accumulate before onProgress is called
// again. A model is hundreds of megabytes and Read returns in tens of
// kilobytes; reporting every read would take the tracker's mutex a hundred
// thousand times to move a progress bar that is a few hundred pixels wide.
const progressInterval = 1 << 20 // 1 MiB

// sizeSlack is how far past the pinned SizeBytes the body is allowed to run
// before the read is cut off. The size is checked exactly afterwards, so
// this is not the validation — it is the ceiling that stops a wrong or
// hostile URL from filling the disk while we find out it was wrong.
const sizeSlack = 1 << 20 // 1 MiB

// maxUnsizedBytes caps a component that pinned no SizeBytes. Something has
// to bound the write, and a registry entry that forgot its size should fail
// loudly at a gigabyte rather than quietly consume a volume.
const maxUnsizedBytes = 1 << 30 // 1 GiB

// client is this project's first and only outbound HTTP client.
//
// It has no Client.Timeout on purpose. These downloads are hundreds of
// megabytes and some of the people running this server are on connections
// where that legitimately takes an hour; a blanket deadline would fail the
// slow-link case that most needs to succeed. What is bounded instead is the
// part that should never be slow — connecting, the TLS handshake, and
// waiting for response headers — with cancellation for the rest coming from
// the caller's context, which is how an admin's Cancel button and server
// shutdown both reach an in-flight body.
var client = &http.Client{
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	},
	// Every hop is re-checked, not just the first. A pinned https URL that
	// 302s to plain http on some CDN would otherwise silently downgrade the
	// one connection this product makes.
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return checkURL(req.URL.String())
	},
}

// checkURL rejects a URL this server should not fetch.
//
// https is required, with one exception: plain http to a loopback host.
// That is not a hole in the no-outbound-connection promise, it is outside
// it — a request to 127.0.0.1 cannot leave the machine. Allowing it is what
// lets the install path be exercised by a test and by an operator with a
// local mirror without either one needing a certificate.
func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("setup: unparseable download URL: %w", err)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopback(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("setup: refusing plain http to a non-loopback host (%s)", u.Host)
	default:
		return fmt.Errorf("setup: refusing download URL scheme %q", u.Scheme)
	}
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// tempPrefix is the prefix every in-flight download for c carries.
//
// The leading dot is load-bearing for the same reason it is in
// internal/remux: the scan walk skips dotfiles, so a temp left by a killed
// process is never indexed as media. The asset's own name follows so a
// sweep can tell one component's leftovers from another's.
func tempPrefix(c Component) string { return "." + c.AssetFile + "-" }

// sweepTemps removes leftovers from an install that never finished.
//
// Without this a server killed mid-download leaks the bytes it had already
// written, permanently and invisibly — the file is a dotfile, so nothing
// else in the product will ever mention it. Best-effort: a failure here
// must not stop the install that is about to write a good copy.
func sweepTemps(dir string, c Component) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := tempPrefix(c)
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), prefix) {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// Install fetches c into <dataDir>/plugins and returns once the file is in
// place, or returns an error having left nothing behind.
//
// onProgress, if non-nil, is called with the running byte count roughly
// every progressInterval bytes. It is called from this goroutine, so a slow
// callback slows the download.
//
// The write follows internal/remux's idiom exactly — temp file beside the
// destination so the commit is a same-filesystem rename, a committed flag
// with a deferred cleanup, and verification before the rename rather than
// after. The one part of that idiom that does *not* transfer is
// fsattr.PreserveTo: it copies a source file's mode onto the destination,
// and a download has no source file. os.CreateTemp makes 0600, which would
// leave the asset unreadable to anything not running as this user, so the
// mode is set explicitly instead.
//
// Reinstalling over an existing asset is allowed and is the repair path for
// the truncated file Status.Bytes vs ExpectedBytes exists to make visible.
// The rename is atomic, so a failed repair leaves the previous file intact.
func Install(ctx context.Context, dataDir string, c Component, onProgress func(int64)) error {
	dst := Path(dataDir, c)
	if dst == "" {
		return ErrNoDataDir
	}
	if c.DownloadURL == "" || c.SHA256 == "" {
		return ErrNotDownloadable
	}
	if err := checkURL(c.DownloadURL); err != nil {
		return err
	}

	dir := filepath.Dir(dst)
	// Created here, on first install, rather than at boot: an empty
	// plugins/ on every server that will never have one is noise, which is
	// why Probe only ever stats.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("setup: creating %s: %w", dir, err)
	}
	sweepTemps(dir, c)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.DownloadURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("setup: fetching %s: %w", c.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("setup: fetching %s: upstream returned %s", c.Name, resp.Status)
	}

	tmp, err := os.CreateTemp(dir, tempPrefix(c)+"*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		tmp.Close()
		if !committed {
			os.Remove(tmpName)
		}
	}()

	limit := int64(maxUnsizedBytes)
	if c.SizeBytes > 0 {
		limit = c.SizeBytes + sizeSlack
	}

	sum := sha256.New()
	n, err := copyProgress(io.MultiWriter(tmp, sum), io.LimitReader(resp.Body, limit), onProgress)
	if err != nil {
		return fmt.Errorf("setup: downloading %s: %w", c.Name, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("setup: writing %s: %w", c.Name, err)
	}

	// Size first: a truncated transfer and a wrong file both fail the
	// digest, but only one of them has a diagnosis a person can act on.
	if c.SizeBytes > 0 && n != c.SizeBytes {
		return fmt.Errorf("setup: %s is %d bytes, expected %d", c.Name, n, c.SizeBytes)
	}
	if n >= limit {
		return fmt.Errorf("setup: %s exceeded its %d byte ceiling", c.Name, limit)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); !strings.EqualFold(got, c.SHA256) {
		return fmt.Errorf("setup: %s checksum mismatch: got %s, pinned %s", c.Name, got, c.SHA256)
	}

	// 0644 rather than the 0600 os.CreateTemp gives us: the asset is data
	// to be read, and a container that runs the server and its tooling as
	// different users should not find it unreadable.
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return fmt.Errorf("setup: installing %s: %w", c.Name, err)
	}
	committed = true
	return nil
}

// Remove deletes c's installed asset. A component that is not installed is
// not an error: the button that calls this exists to make the file absent,
// and it already is.
func Remove(dataDir string, c Component) error {
	path := Path(dataDir, c)
	if path == "" {
		return ErrNoDataDir
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// copyProgress is io.Copy with a byte counter that reports outward.
//
// Written out rather than using io.Copy with a wrapping io.Writer because
// the reporting interval belongs to the copy, not to a writer some other
// caller might reuse at a different rate.
func copyProgress(dst io.Writer, src io.Reader, onProgress func(int64)) (int64, error) {
	buf := make([]byte, 128*1024)
	var total, reported int64
	for {
		nr, err := src.Read(buf)
		if nr > 0 {
			nw, werr := dst.Write(buf[:nr])
			total += int64(nw)
			if werr != nil {
				return total, werr
			}
			if nw != nr {
				return total, io.ErrShortWrite
			}
			if onProgress != nil && total-reported >= progressInterval {
				reported = total
				onProgress(total)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return total, err
		}
	}
	if onProgress != nil && total != reported {
		onProgress(total)
	}
	return total, nil
}
