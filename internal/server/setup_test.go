package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/setup"
)

// registerComponent swaps in a throwaway registry for one test. The real one
// is empty until a feature adds an entry, so without this the endpoint can
// only ever be tested against nothing.
func registerComponent(t *testing.T, cs ...setup.Component) {
	t.Helper()
	prev := setup.Components
	setup.Components = cs
	t.Cleanup(func() { setup.Components = prev })
}

// TestSetupEmptyRegistry is the state every server ships in: the mechanism
// exists, nothing is registered yet. The page must be able to tell that
// apart from a failure, which means components has to arrive as [] and not
// as null or a missing key.
func TestSetupEmptyRegistry(t *testing.T) {
	registerComponent(t)
	store := mtest.Store(t)
	dataDir := t.TempDir()
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: dataDir})

	w := request(t, h, "GET", "/api/setup", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/setup = %d, body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), `"components":[]`) {
		t.Errorf("empty registry did not serialize as []: %s", w.Body)
	}

	var view setupView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	// Off is the shipped state, with no row ever written for it — the
	// absence of the setting is how the default is expressed.
	if view.DownloadsEnabled {
		t.Error("downloads reported enabled on a fresh store")
	}
	// The data dir has to have arrived from Options, or the page cannot tell
	// an operator where to place a file by hand.
	if want := filepath.Join(dataDir, setup.Dir); view.PluginDir != want {
		t.Errorf("plugin_dir = %q, want %q", view.PluginDir, want)
	}
}

// TestSetupReportsInstalledComponent proves the data dir is threaded all the
// way from Options to the probe: a file placed under it shows up as found.
func TestSetupReportsInstalledComponent(t *testing.T) {
	registerComponent(t, setup.Component{
		Name: "test-model", Kind: setup.KindLocalAsset,
		Enables: "a capability", AssetFile: "test-model.bin", SizeBytes: 5,
	})
	store := mtest.Store(t)
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, setup.Dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, setup.Dir, "test-model.bin"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: dataDir})

	w := request(t, h, "GET", "/api/setup", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/setup = %d, body %s", w.Code, w.Body)
	}
	var view setupView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Components) != 1 {
		t.Fatalf("reported %d components, want 1", len(view.Components))
	}
	if !view.Components[0].Found || view.Components[0].Bytes != 5 {
		t.Errorf("installed component reported as %+v", view.Components[0])
	}
}

// TestSetupNoDataDir covers a server constructed without one. Nothing can be
// installed, and the page must say so rather than naming a relative path.
func TestSetupNoDataDir(t *testing.T) {
	registerComponent(t, setup.Component{Name: "test-model", AssetFile: "test-model.bin"})
	store := mtest.Store(t)
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir()})

	w := request(t, h, "GET", "/api/setup", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/setup = %d, body %s", w.Code, w.Body)
	}
	var view setupView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.PluginDir != "" {
		t.Errorf("plugin_dir = %q with no data dir configured", view.PluginDir)
	}
	if view.Components[0].Found {
		t.Error("reported a component found with no data dir configured")
	}
}

// TestSetupReportsDownloadsEnabled reads the switch back through the
// endpoint. There is no setter yet — the installer is a separate change —
// so this writes the row directly, which also pins the encoding that setter
// will have to produce.
func TestSetupReportsDownloadsEnabled(t *testing.T) {
	registerComponent(t)
	store := mtest.Store(t)
	if err := store.SetSetting(context.Background(), db.SettingSetupDownloadsEnabled, "1"); err != nil {
		t.Fatal(err)
	}
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})

	w := request(t, h, "GET", "/api/setup", "secret")
	var view setupView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.DownloadsEnabled {
		t.Error("downloads_enabled false after the setting was turned on")
	}
}

// TestSetupRequiresAdmin: the page names filesystem paths and reports
// whether this server may open an outbound connection. That is operator
// information, gated the same way /api/users is.
func TestSetupRequiresAdmin(t *testing.T) {
	h, _, _ := testServer(t)

	if w := request(t, h, "GET", "/api/setup", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated: got %d, want 401", w.Code)
	}
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	cookie := login(t, h, "viewer1", "passphrase1")
	if w := jsonReq(t, h, "GET", "/api/setup", "", cookie); w.Code != http.StatusForbidden {
		t.Errorf("non-admin: got %d, want 403", w.Code)
	}
}

// ---------------------------------------------------------------- stage 2

// pinned builds a component served by a loopback origin. Plain http is what
// setup.checkURL's loopback exception is for: the install path is
// exercisable end to end without a certificate, and 127.0.0.1 cannot leave
// the machine.
func pinned(t *testing.T, body []byte) (setup.Component, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(body)
	return setup.Component{
		Name: "test-model", Kind: setup.KindLocalAsset,
		Enables:     "a capability",
		AssetFile:   "test-model.bin",
		DownloadURL: srv.URL + "/test-model.bin",
		SHA256:      hex.EncodeToString(sum[:]),
		SizeBytes:   int64(len(body)),
	}, srv
}

// blocking serves a component that writes a first chunk and then stalls
// until the test releases it, so an install can be observed mid-flight.
func blocking(t *testing.T) (setup.Component, chan struct{}, chan struct{}) {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, 2<<20)) // past the 1 MiB progress interval
		w.(http.Flusher).Flush()
		once.Do(func() { close(started) })
		<-release
	}))
	t.Cleanup(srv.Close)
	return setup.Component{
		Name: "slow-model", Kind: setup.KindLocalAsset,
		Enables:     "a capability",
		AssetFile:   "slow-model.bin",
		DownloadURL: srv.URL + "/slow-model.bin",
		SHA256:      strings.Repeat("ab", 32),
		SizeBytes:   64 << 20,
	}, started, release
}

func setupState(t *testing.T, h http.Handler) setupView {
	t.Helper()
	w := request(t, h, "GET", "/api/setup", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/setup = %d, body %s", w.Code, w.Body)
	}
	var view setupView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	return view
}

// waitFor polls the endpoint the page polls, rather than reaching into the
// tracker: what matters is that the state a client can see converges.
func waitFor(t *testing.T, h http.Handler, what string, ok func(setupView) bool) setupView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		view := setupState(t, h)
		if ok(view) {
			return view
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; last state %+v", what, view.Components)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func enableDownloads(t *testing.T, h http.Handler) {
	t.Helper()
	w := adminReq(t, h, "PATCH", "/api/setup", `{"downloads_enabled":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH /api/setup = %d, body %s", w.Code, w.Body)
	}
}

// TestSetupInstallRefusedWithDownloadsOff is one of the two tests the
// tracker item names for this stage. Off is the shipped state, and it is
// the whole promise: no switch, no connection, whatever is registered and
// whoever asks.
func TestSetupInstallRefusedWithDownloadsOff(t *testing.T) {
	body := []byte("a plausible model file")
	c, srv := pinned(t, body)
	// If the refusal ever stops working, the origin is the witness: it must
	// never be asked for anything.
	var hits atomic.Int64
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(body)
	})
	registerComponent(t, c)
	dataDir := t.TempDir()
	_, h := newServer(Options{Store: mtest.Store(t), Token: "secret", ThumbDir: t.TempDir(), DataDir: dataDir})

	w := adminReq(t, h, "POST", "/api/setup/test-model/install", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("install with the switch off = %d, want 403; body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "turned off") {
		t.Errorf("refusal does not explain itself: %s", w.Body)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the origin was contacted %d times with downloads disabled", n)
	}
	if _, err := os.Stat(filepath.Join(dataDir, setup.Dir)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a refused install created the plugin directory")
	}
}

// TestSetupPatchTogglesDownloads: the setter, and the document it returns.
func TestSetupPatchTogglesDownloads(t *testing.T) {
	registerComponent(t)
	_, h := newServer(Options{Store: mtest.Store(t), Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})

	if setupState(t, h).DownloadsEnabled {
		t.Fatal("downloads enabled on a fresh store")
	}

	w := adminReq(t, h, "PATCH", "/api/setup", `{"downloads_enabled":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d, body %s", w.Code, w.Body)
	}
	// The PATCH response is the full document, so a client never re-fetches
	// to learn what it now holds.
	var patched setupView
	if err := json.Unmarshal(w.Body.Bytes(), &patched); err != nil {
		t.Fatal(err)
	}
	if !patched.DownloadsEnabled {
		t.Error("PATCH response does not reflect the change it just made")
	}
	if patched.Components == nil {
		t.Error("PATCH response dropped components; it must be the same document GET serves")
	}
	if !setupState(t, h).DownloadsEnabled {
		t.Error("the change did not persist")
	}

	// And back off again — the switch has to be reversible, or an operator
	// cannot return the server to silence.
	if w := adminReq(t, h, "PATCH", "/api/setup", `{"downloads_enabled":false}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH off = %d, body %s", w.Code, w.Body)
	}
	if setupState(t, h).DownloadsEnabled {
		t.Error("the switch could not be turned back off")
	}

	// An absent field changes nothing, per the settingsPatch convention.
	enableDownloads(t, h)
	if w := adminReq(t, h, "PATCH", "/api/setup", `{}`); w.Code != http.StatusOK {
		t.Fatalf("empty PATCH = %d", w.Code)
	}
	if !setupState(t, h).DownloadsEnabled {
		t.Error("an empty patch cleared the switch")
	}

	if w := adminReq(t, h, "PATCH", "/api/setup", `not json`); w.Code != http.StatusBadRequest {
		t.Errorf("malformed PATCH = %d, want 400", w.Code)
	}
}

// TestSetupInstallEndToEnd drives the whole mechanism the way the page
// will: turn the switch on, install, watch progress, see the file land.
func TestSetupInstallEndToEnd(t *testing.T) {
	body := make([]byte, 3<<20) // large enough to cross the progress interval
	for i := range body {
		body[i] = byte(i)
	}
	c, _ := pinned(t, body)
	registerComponent(t, c)
	dataDir := t.TempDir()
	_, h := newServer(Options{Store: mtest.Store(t), Token: "secret", ThumbDir: t.TempDir(), DataDir: dataDir})
	enableDownloads(t, h)

	w := adminReq(t, h, "POST", "/api/setup/test-model/install", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("install = %d, want 202; body %s", w.Code, w.Body)
	}
	// 202 carries the same document GET serves, so the client that started
	// the install renders progress from the response it already has.
	var accepted setupView
	if err := json.Unmarshal(w.Body.Bytes(), &accepted); err != nil {
		t.Fatal(err)
	}
	if len(accepted.Components) != 1 {
		t.Fatalf("202 body is not the setup document: %s", w.Body)
	}

	view := waitFor(t, h, "the install to finish", func(v setupView) bool {
		return !v.Components[0].Installing
	})
	got := view.Components[0]
	if got.Error != "" {
		t.Fatalf("install failed: %s", got.Error)
	}
	if !got.Found || got.Bytes != int64(len(body)) {
		t.Fatalf("component after install: %+v", got)
	}
	on, err := os.ReadFile(filepath.Join(dataDir, setup.Dir, c.AssetFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(on, body) {
		t.Error("installed bytes differ from what the origin served")
	}
}

// TestSetupInstallReportsProgress: an install in flight has to be visible
// on the document the page already polls, or a several-minute download
// looks like a page that did nothing.
func TestSetupInstallReportsProgress(t *testing.T) {
	c, started, release := blocking(t)
	defer close(release)
	registerComponent(t, c)
	_, h := newServer(Options{Store: mtest.Store(t), Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
	enableDownloads(t, h)

	if w := adminReq(t, h, "POST", "/api/setup/slow-model/install", ""); w.Code != http.StatusAccepted {
		t.Fatalf("install = %d, body %s", w.Code, w.Body)
	}
	<-started

	view := waitFor(t, h, "progress to be reported", func(v setupView) bool {
		return v.Components[0].DownloadedBytes > 0
	})
	got := view.Components[0]
	if !got.Installing {
		t.Error("a download in flight is not reported as installing")
	}
	if got.Found {
		t.Error("a partial download is reported as found; nothing may be visible before the checksum passes")
	}
	if got.ExpectedBytes != c.SizeBytes {
		t.Errorf("expected_bytes = %d, want %d — progress needs a denominator", got.ExpectedBytes, c.SizeBytes)
	}

	// A second install of the same component must not start alongside it.
	if w := adminReq(t, h, "POST", "/api/setup/slow-model/install", ""); w.Code != http.StatusConflict {
		t.Errorf("concurrent install = %d, want 409", w.Code)
	}
}

// TestSetupRemoveCancelsInstall: an admin who started a 500 MB fetch by
// mistake must be able to stop it without restarting the server.
func TestSetupRemoveCancelsInstall(t *testing.T) {
	c, started, release := blocking(t)
	defer close(release)
	registerComponent(t, c)
	dataDir := t.TempDir()
	_, h := newServer(Options{Store: mtest.Store(t), Token: "secret", ThumbDir: t.TempDir(), DataDir: dataDir})
	enableDownloads(t, h)

	if w := adminReq(t, h, "POST", "/api/setup/slow-model/install", ""); w.Code != http.StatusAccepted {
		t.Fatalf("install = %d, body %s", w.Code, w.Body)
	}
	<-started
	waitFor(t, h, "the install to be in flight", func(v setupView) bool {
		return v.Components[0].Installing
	})

	w := adminReq(t, h, "DELETE", "/api/setup/slow-model", "")
	if w.Code != http.StatusOK {
		t.Fatalf("cancel = %d, body %s", w.Code, w.Body)
	}
	var view setupView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Components[0].Installing {
		t.Error("the job is still reported as installing after being cancelled")
	}
	// Cancelling is the admin's own act, not a fault: it must not leave an
	// error on the page.
	if view.Components[0].Error != "" {
		t.Errorf("cancelling left an error on the row: %q", view.Components[0].Error)
	}

	// And the partial download must be gone — these are dotfiles, so a leak
	// here is one nothing else in the product would ever surface.
	waitFor(t, h, "the partial download to be cleaned up", func(setupView) bool {
		entries, err := os.ReadDir(filepath.Join(dataDir, setup.Dir))
		if err != nil {
			return true // never created, which is also clean
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				return false
			}
		}
		return true
	})
	if _, err := os.Stat(filepath.Join(dataDir, setup.Dir, c.AssetFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a cancelled install published a file")
	}
}

// TestSetupRemoveDeletesAsset, including with the switch off: removing a
// file is not a network act, and an operator on a server that may never
// fetch must still be able to undo a hand-placed asset.
func TestSetupRemoveDeletesAsset(t *testing.T) {
	c := setup.Component{
		Name: "test-model", Kind: setup.KindLocalAsset,
		Enables: "a capability", AssetFile: "test-model.bin", SizeBytes: 5,
	}
	registerComponent(t, c)
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, setup.Dir), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dataDir, setup.Dir, c.AssetFile)
	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, h := newServer(Options{Store: mtest.Store(t), Token: "secret", ThumbDir: t.TempDir(), DataDir: dataDir})

	if setupState(t, h).DownloadsEnabled {
		t.Fatal("downloads should be off for this test")
	}
	w := adminReq(t, h, "DELETE", "/api/setup/test-model", "")
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE with the switch off = %d, body %s", w.Code, w.Body)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Error("the asset survived DELETE")
	}
	if setupState(t, h).Components[0].Found {
		t.Error("the removed asset is still reported as found")
	}
	// Idempotent: the button exists to make the file absent, and it is.
	if w := adminReq(t, h, "DELETE", "/api/setup/test-model", ""); w.Code != http.StatusOK {
		t.Errorf("second DELETE = %d, want 200", w.Code)
	}
}

// TestSetupRemoveClearsFailure: an error from an attempt that failed an
// hour ago must not outlive the component it was about, or the page shows
// a fault for something that is simply not installed.
func TestSetupRemoveClearsFailure(t *testing.T) {
	body := []byte("a plausible model file")
	c, _ := pinned(t, body)
	c.SHA256 = strings.Repeat("cd", 32) // will not match
	registerComponent(t, c)
	_, h := newServer(Options{Store: mtest.Store(t), Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
	enableDownloads(t, h)

	if w := adminReq(t, h, "POST", "/api/setup/test-model/install", ""); w.Code != http.StatusAccepted {
		t.Fatalf("install = %d", w.Code)
	}
	view := waitFor(t, h, "the install to fail", func(v setupView) bool {
		return v.Components[0].Error != ""
	})
	if !strings.Contains(view.Components[0].Error, "checksum") {
		t.Errorf("failure is not explained on the row: %q", view.Components[0].Error)
	}
	if view.Components[0].Found {
		t.Error("a failed install left a file at the destination")
	}

	if w := adminReq(t, h, "DELETE", "/api/setup/test-model", ""); w.Code != http.StatusOK {
		t.Fatalf("DELETE = %d", w.Code)
	}
	if got := setupState(t, h).Components[0].Error; got != "" {
		t.Errorf("the stale failure survived removal: %q", got)
	}
}

func TestSetupInstallRejections(t *testing.T) {
	unpinned := setup.Component{
		Name: "byhand", Kind: setup.KindLocalAsset,
		Enables: "a capability", AssetFile: "byhand.bin",
	}
	registerComponent(t, unpinned)

	t.Run("unknown component", func(t *testing.T) {
		_, h := newServer(Options{Store: mtest.Store(t), Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
		enableDownloads(t, h)
		if w := adminReq(t, h, "POST", "/api/setup/nope/install", ""); w.Code != http.StatusNotFound {
			t.Errorf("unknown component = %d, want 404", w.Code)
		}
		if w := adminReq(t, h, "DELETE", "/api/setup/nope", ""); w.Code != http.StatusNotFound {
			t.Errorf("DELETE unknown component = %d, want 404", w.Code)
		}
	})

	// A component with nothing pinned is install-by-hand only. That is a
	// legitimate registry entry, and the refusal must say so rather than
	// look like a failed fetch.
	t.Run("nothing pinned", func(t *testing.T) {
		_, h := newServer(Options{Store: mtest.Store(t), Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
		enableDownloads(t, h)
		w := adminReq(t, h, "POST", "/api/setup/byhand/install", "")
		if w.Code != http.StatusConflict {
			t.Fatalf("unpinned component = %d, want 409; body %s", w.Code, w.Body)
		}
		if !strings.Contains(w.Body.String(), "by hand") {
			t.Errorf("refusal does not name the alternative: %s", w.Body)
		}
	})

	// No data dir is a real state, not a hypothetical — the other fixtures
	// in this file construct servers without one.
	t.Run("no data dir", func(t *testing.T) {
		_, h := newServer(Options{Store: mtest.Store(t), Token: "secret", ThumbDir: t.TempDir()})
		enableDownloads(t, h)
		if w := adminReq(t, h, "POST", "/api/setup/byhand/install", ""); w.Code != http.StatusConflict {
			t.Errorf("install with no data dir = %d, want 409", w.Code)
		}
	})
}

// TestSetupWriteRoutesRequireAdmin extends the read-side gate to everything
// stage 2 added. These change what the server does on the network and what
// is on its disk; none may be reachable by a viewer.
func TestSetupWriteRoutesRequireAdmin(t *testing.T) {
	registerComponent(t, setup.Component{
		Name: "test-model", Kind: setup.KindLocalAsset,
		Enables: "a capability", AssetFile: "test-model.bin",
	})
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"viewer2","password":"passphrase2","roles":{"clips":"viewer"}}`)
	cookie := login(t, h, "viewer2", "passphrase2")

	for _, tc := range []struct{ method, path, body string }{
		{"PATCH", "/api/setup", `{"downloads_enabled":true}`},
		{"POST", "/api/setup/test-model/install", ""},
		{"DELETE", "/api/setup/test-model", ""},
	} {
		if w := jsonReq(t, h, tc.method, tc.path, tc.body, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s unauthenticated: got %d, want 401", tc.method, tc.path, w.Code)
		}
		if w := jsonReq(t, h, tc.method, tc.path, tc.body, cookie); w.Code != http.StatusForbidden {
			t.Errorf("%s %s as viewer: got %d, want 403", tc.method, tc.path, w.Code)
		}
	}
}
