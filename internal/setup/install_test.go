package setup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// serveBytes stands up a loopback origin for one test. Plain http is
// deliberate and is what checkURL's loopback exception exists for: the fetch
// path should be exercisable without a certificate, and a request to
// 127.0.0.1 cannot leave the machine.
func serveBytes(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// downloadable builds a component pinned to srv serving body.
func downloadable(srv *httptest.Server, body []byte) Component {
	c := testComponent()
	c.DownloadURL = srv.URL + "/" + c.AssetFile
	c.SHA256 = digest(body)
	c.SizeBytes = int64(len(body))
	return c
}

// leftovers reports the temp files a failed install should not have left
// behind. Anything matching the temp prefix is a leak: these are dotfiles,
// so nothing else in the product would ever surface one.
func leftovers(t *testing.T, dataDir string, c Component) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dataDir, Dir))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempPrefix(c)) {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestInstallSucceeds(t *testing.T) {
	body := []byte("a plausible model file")
	srv := serveBytes(t, body)
	c := downloadable(srv, body)
	dataDir := t.TempDir()

	// The plugins dir must not have to exist first: Probe never creates it,
	// so the installer is what brings it into being on first use.
	var lastProgress int64
	if err := Install(context.Background(), dataDir, c, func(n int64) { lastProgress = n }); err != nil {
		t.Fatalf("Install: %v", err)
	}

	got, err := os.ReadFile(Path(dataDir, c))
	if err != nil {
		t.Fatalf("reading installed asset: %v", err)
	}
	if string(got) != string(body) {
		t.Errorf("installed %q, want %q", got, body)
	}
	// 0644, not os.CreateTemp's 0600: the asset is data to be read.
	fi, err := os.Stat(Path(dataDir, c))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o644 {
		t.Errorf("installed mode %v, want 0644", perm)
	}
	if lastProgress != int64(len(body)) {
		t.Errorf("final progress %d, want %d", lastProgress, len(body))
	}
	if n := leftovers(t, dataDir, c); len(n) != 0 {
		t.Errorf("temp files left after a successful install: %v", n)
	}

	// And the probe must now agree, which is the whole point of installing.
	register(t, c)
	if st := Probe(dataDir)[0]; !st.Found || st.Bytes != int64(len(body)) {
		t.Errorf("probe disagrees with the installer: %+v", st)
	}
}

// TestInstallChecksumMismatch is one of the two tests the tracker item names
// for this stage. A file that fails its pinned digest must not reach the
// destination, and must not leave the partial download behind either.
func TestInstallChecksumMismatch(t *testing.T) {
	body := []byte("a plausible model file")
	srv := serveBytes(t, body)
	c := downloadable(srv, body)
	c.SHA256 = digest([]byte("something else entirely"))
	dataDir := t.TempDir()

	err := Install(context.Background(), dataDir, c, nil)
	if err == nil {
		t.Fatal("a file failing its pinned digest was installed")
	}
	if !strings.Contains(err.Error(), "checksum mismatch") {
		t.Errorf("error does not name the cause: %v", err)
	}
	if _, err := os.Stat(Path(dataDir, c)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a partial file was left at the destination")
	}
	if n := leftovers(t, dataDir, c); len(n) != 0 {
		t.Errorf("temp files left after a rejected install: %v", n)
	}
}

// TestInstallRejectsWrongSize: a truncated transfer fails the digest too,
// but "is 12 bytes, expected 22" is a diagnosis and "checksum mismatch" is
// not, so the size is checked first and reported on its own.
func TestInstallRejectsWrongSize(t *testing.T) {
	body := []byte("a plausible model file")
	srv := serveBytes(t, body[:12])
	c := downloadable(srv, body)
	dataDir := t.TempDir()

	err := Install(context.Background(), dataDir, c, nil)
	if err == nil || !strings.Contains(err.Error(), "expected") {
		t.Fatalf("truncated download: err = %v, want a size complaint", err)
	}
	if _, err := os.Stat(Path(dataDir, c)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a truncated file was installed")
	}
}

// TestInstallStopsAtCeiling proves the LimitReader bounds the write. A URL
// that turns out to serve something enormous must stop at the ceiling
// rather than at the size of the disk.
func TestInstallStopsAtCeiling(t *testing.T) {
	c := testComponent()
	c.SizeBytes = 16
	c.SHA256 = digest([]byte("irrelevant"))
	huge := 4 * sizeSlack

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 32*1024)
		for written := 0; written < huge; written += len(buf) {
			if _, err := w.Write(buf); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	c.DownloadURL = srv.URL + "/oversized.bin"
	dataDir := t.TempDir()

	err := Install(context.Background(), dataDir, c, nil)
	if err == nil {
		t.Fatal("an oversized body was accepted")
	}
	if n := leftovers(t, dataDir, c); len(n) != 0 {
		t.Errorf("temp files left after an oversized install: %v", n)
	}
}

func TestInstallRejectsPlainHTTPToRemoteHost(t *testing.T) {
	c := testComponent()
	c.DownloadURL = "http://models.example.invalid/model.bin"
	c.SHA256 = digest(nil)

	err := Install(context.Background(), t.TempDir(), c, nil)
	if err == nil || !strings.Contains(err.Error(), "plain http") {
		t.Fatalf("err = %v, want a refusal to use plain http off-host", err)
	}
}

func TestInstallRejectsNonHTTPScheme(t *testing.T) {
	c := testComponent()
	c.DownloadURL = "file:///etc/passwd"
	c.SHA256 = digest(nil)

	err := Install(context.Background(), t.TempDir(), c, nil)
	if err == nil || !strings.Contains(err.Error(), "scheme") {
		t.Fatalf("err = %v, want a scheme refusal", err)
	}
}

func TestInstallRejectsNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer srv.Close()
	c := testComponent()
	c.DownloadURL = srv.URL + "/missing.bin"
	c.SHA256 = digest(nil)
	dataDir := t.TempDir()

	err := Install(context.Background(), dataDir, c, nil)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v, want the upstream status named", err)
	}
	if n := leftovers(t, dataDir, c); len(n) != 0 {
		t.Errorf("a temp file was created for a request that never got a body: %v", n)
	}
}

// TestInstallCancelled is the Cancel button and server shutdown, which
// reach an in-flight body the same way. Neither may leave a partial file.
func TestInstallCancelled(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, 32*1024))
		w.(http.Flusher).Flush()
		close(started)
		<-release
	}))
	defer srv.Close()
	defer close(release)

	c := testComponent()
	c.DownloadURL = srv.URL + "/slow.bin"
	c.SizeBytes = 10 << 20
	c.SHA256 = digest(nil)
	dataDir := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()

	if err := Install(ctx, dataDir, c, nil); err == nil {
		t.Fatal("a cancelled download reported success")
	}
	if _, err := os.Stat(Path(dataDir, c)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a cancelled download left a file at the destination")
	}
	if n := leftovers(t, dataDir, c); len(n) != 0 {
		t.Errorf("temp files left after a cancelled install: %v", n)
	}
}

// TestInstallSweepsStaleTemp: a server killed mid-download leaks a dotfile
// nothing else in the product will ever mention. The next install is the
// only thing positioned to notice.
func TestInstallSweepsStaleTemp(t *testing.T) {
	body := []byte("a plausible model file")
	srv := serveBytes(t, body)
	c := downloadable(srv, body)
	dataDir := t.TempDir()

	dir := filepath.Join(dataDir, Dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, tempPrefix(c)+"123456")
	if err := os.WriteFile(stale, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	// A different component's leftover must survive: the sweep is scoped by
	// asset name, not "delete every dotfile here".
	other := filepath.Join(dir, ".other-model.bin-999")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Install(context.Background(), dataDir, c, nil); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Error("a stale temp for this component survived the next install")
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("the sweep removed another component's temp file")
	}
}

func TestInstallWithoutDataDir(t *testing.T) {
	c := testComponent()
	c.DownloadURL = "https://example.invalid/model.bin"
	c.SHA256 = digest(nil)

	if err := Install(context.Background(), "", c, nil); !errors.Is(err, ErrNoDataDir) {
		t.Fatalf("err = %v, want ErrNoDataDir", err)
	}
}

// TestInstallUnpinnedComponent: a registry entry with nothing pinned is
// install-by-hand only. That is a legitimate entry, and the refusal has to
// be distinguishable from a failed fetch so the page can say which it is.
func TestInstallUnpinnedComponent(t *testing.T) {
	if err := Install(context.Background(), t.TempDir(), testComponent(), nil); !errors.Is(err, ErrNotDownloadable) {
		t.Fatalf("err = %v, want ErrNotDownloadable", err)
	}
}

// TestInstallOverExisting is the repair path for the truncated file
// Status.Bytes vs ExpectedBytes exists to make visible.
func TestInstallOverExisting(t *testing.T) {
	body := []byte("a plausible model file")
	srv := serveBytes(t, body)
	c := downloadable(srv, body)
	dataDir := t.TempDir()
	place(t, dataDir, c.AssetFile, "truncated")

	if err := Install(context.Background(), dataDir, c, nil); err != nil {
		t.Fatalf("Install over an existing file: %v", err)
	}
	got, err := os.ReadFile(Path(dataDir, c))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(body) {
		t.Errorf("repair left %q, want %q", got, body)
	}
}

// TestInstallFailureLeavesExistingIntact: the rename is atomic, so a failed
// repair must not cost the operator the copy they already had.
func TestInstallFailureLeavesExistingIntact(t *testing.T) {
	body := []byte("a plausible model file")
	srv := serveBytes(t, body)
	c := downloadable(srv, body)
	c.SHA256 = digest([]byte("wrong"))
	dataDir := t.TempDir()
	place(t, dataDir, c.AssetFile, "the good copy")

	if err := Install(context.Background(), dataDir, c, nil); err == nil {
		t.Fatal("a bad download replaced a good file")
	}
	got, err := os.ReadFile(Path(dataDir, c))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "the good copy" {
		t.Errorf("existing asset is now %q", got)
	}
}

func TestRemove(t *testing.T) {
	c := testComponent()
	dataDir := t.TempDir()
	place(t, dataDir, c.AssetFile, "hello")

	if err := Remove(dataDir, c); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(Path(dataDir, c)); !errors.Is(err, os.ErrNotExist) {
		t.Error("the asset survived Remove")
	}
	// Idempotent: the button exists to make the file absent, and it is.
	if err := Remove(dataDir, c); err != nil {
		t.Errorf("removing an absent asset: %v", err)
	}
}
