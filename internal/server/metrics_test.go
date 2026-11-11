package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// TestMetricsEndpointAuth covers the deviation from Prometheus convention and
// the reason for it: an open /metrics publishes an inventory of someone's
// media collection — library ids, file counts, bytes, when each drive is
// connected — and docker-compose binds 0.0.0.0 with host networking.
func TestMetricsEndpointAuth(t *testing.T) {
	// The endpoint is on because a metrics credential is configured; the admin
	// token alone would not expose it.
	store := mtest.Store(t)
	_, h := newServer(Options{Store: store, Token: "secret",
		MetricsToken: "scrapeme", ThumbDir: t.TempDir()})

	get := func(token string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", "/metrics", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	if w := get(""); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated scrape = %d, want 401", w.Code)
	} else if w.Header().Get("WWW-Authenticate") == "" {
		t.Error("a 401 should say how to authenticate")
	}
	if w := get("wrong"); w.Code != http.StatusUnauthorized {
		t.Errorf("bad credential = %d, want 401", w.Code)
	}

	// The admin token is accepted so existing automation needs no change.
	w := get("secret")
	if w.Code != http.StatusOK {
		t.Fatalf("admin token scrape = %d, body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "tidecomb_build_info") {
		t.Errorf("scrape did not contain the metrics:\n%s", w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", w.Header().Get("Cache-Control"))
	}
}

// TestMetricsTokenAuthorizesOnlyMetrics is the reason for a dedicated
// credential: it must not become a key to the rest of the server.
func TestMetricsTokenAuthorizesOnlyMetrics(t *testing.T) {
	s := mtest.Store(t)
	_, h := newServer(Options{Store: s, Token: "admin-secret",
		MetricsToken: "scrape-only", ThumbDir: t.TempDir()})

	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer scrape-only")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("metrics with the metrics token = %d", w.Code)
	}

	// The same credential must open nothing else.
	for _, path := range []string{"/api/libraries", "/api/search", "/api/users"} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer scrape-only")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code == http.StatusOK {
			t.Errorf("%s accepted the metrics token — it must authorize one route", path)
		}
	}
}

// TestMetricsAbsentWithoutACredential: with no token and users present, there
// is no way to authorize a scrape, so the route must not answer at all — and
// must not fall through to the SPA and return index.html with a 200.
func TestMetricsAbsentWithoutACredential(t *testing.T) {
	s := mtest.Store(t)
	srv, h := newServer(Options{Store: s, ThumbDir: t.TempDir()})
	srv.hasUsers.Store(true) // not open mode, and no token configured

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("scrape with no credential configured = %d, want 404", w.Code)
	}
	if strings.Contains(w.Body.String(), "<!doctype html") {
		t.Error("the request fell through to the SPA instead of a real 404")
	}
}

// TestMetricsOpenLoopbackMode: `task run` and a fresh dev server have no token
// and no users, and serve already refuses to bind non-loopback in that state,
// so the endpoint is developable without configuration.
func TestMetricsOpenLoopbackMode(t *testing.T) {
	s := mtest.Store(t)
	_, h := newServer(Options{Store: s, ThumbDir: t.TempDir()})

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Errorf("open-mode scrape = %d, want 200", w.Code)
	}
}

// TestAdminTokenDoesNotExposeMetrics is the gap this closed: most deployments
// set --token, and the endpoint must not appear because of it.
func TestAdminTokenDoesNotExposeMetrics(t *testing.T) {
	store := mtest.Store(t)
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir()})

	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("scrape with only an admin token configured = %d, want 404 — "+
			"setting --token must not expose a network surface", w.Code)
	}
}

// TestEventsAreCounted covers the third rendering: a call site that names what
// happened gets a log line, a library_events row, and a metric, without
// naming any of them separately.
func TestEventsAreCounted(t *testing.T) {
	store := mtest.Store(t)
	srv, h := newServer(Options{Store: store, MetricsToken: "scrapeme",
		ThumbDir: t.TempDir()})

	srv.report(context.Background(), telemetry.Signal{
		Event: telemetry.EventWriteTorn, Library: "clips", Path: "a.mp4",
		Err: errors.New("987 bytes short"),
	})

	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer scrapeme")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `tidecomb_events_total{event="write_torn",library="clips"} 1`) {
		t.Errorf("the reported event was not counted:\n%s", w.Body.String())
	}
	// The file path must never reach a label.
	if strings.Contains(w.Body.String(), "a.mp4") {
		t.Error("a file path leaked into the metrics")
	}
}

// TestDeletingALibraryForgetsItsSeries ties the purge to the handler, beside
// the library_events and job_runs purges DeleteLibrary already does by hand.
func TestDeletingALibraryForgetsItsSeries(t *testing.T) {
	store := mtest.Store(t)
	srv, h := newServer(Options{Store: store, Token: "secret",
		MetricsToken: "scrapeme", ThumbDir: t.TempDir()})
	ctx := context.Background()
	lib := config.Library{ID: "doomed", Name: "Doomed", Path: t.TempDir(),
		Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	srv.report(ctx, telemetry.Signal{Event: telemetry.EventWriteFailed, Library: "doomed"})

	scrape := func() string {
		t.Helper()
		req := httptest.NewRequest("GET", "/metrics", nil)
		req.Header.Set("Authorization", "Bearer scrapeme")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Body.String()
	}
	if !strings.Contains(scrape(), `library="doomed"`) {
		t.Fatal("fixture did not record")
	}

	req := httptest.NewRequest("DELETE", "/api/libraries/doomed", nil)
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("delete = %d, body %s", w.Code, w.Body)
	}
	if strings.Contains(scrape(), `library="doomed"`) {
		t.Error("a deleted library's series survived — it would be reported for " +
			"the life of the process")
	}
}

// TestScrapeDoesNotTouchFiles is the rule this endpoint has to keep as it
// grows: it runs no query the dashboard does not already run per page load,
// and never scans the files table. A GROUP BY over files every 15 seconds is
// how a metrics endpoint becomes the load it was meant to observe.
func TestScrapeDoesNotTouchFiles(t *testing.T) {
	store := mtest.Store(t)
	ctx := context.Background()
	lib := config.Library{ID: "clips", Name: "Clips", Path: t.TempDir(),
		Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	// A file the scrape must not read.
	if err := store.PutFile(ctx, db.File{ID: db.NewID(), Library: "clips",
		Path: "secret/holiday.mp4", Type: "video", Size: 10, Mtime: 1, LastSeen: 1,
		Title: "Holiday"}); err != nil {
		t.Fatal(err)
	}

	_, h := newServer(Options{Store: store, MetricsToken: "scrapeme", ThumbDir: t.TempDir()})
	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer scrapeme")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	body := w.Body.String()

	if !strings.Contains(body, `tidecomb_library_info{library="clips",type="video"}`) {
		t.Errorf("the library inventory is missing:\n%s", body)
	}
	// Nothing about an individual file may appear, by name or by path.
	for _, leaked := range []string{"holiday.mp4", "secret", "Holiday"} {
		if strings.Contains(body, leaked) {
			t.Errorf("file-level detail %q reached the scrape", leaked)
		}
	}
}

// TestOfflineLibraryIsVisible: an offline library skips its scan silently,
// which is right for the UI and invisible to an operator. The gauge is the
// only place that says so.
func TestOfflineLibraryIsVisible(t *testing.T) {
	store := mtest.Store(t)
	ctx := context.Background()
	gone := t.TempDir()
	lib := config.Library{ID: "removable", Name: "Removable", Path: gone,
		Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(gone); err != nil { // unplug it
		t.Fatal(err)
	}

	_, h := newServer(Options{Store: store, MetricsToken: "scrapeme", ThumbDir: t.TempDir()})
	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer scrapeme")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if !strings.Contains(w.Body.String(), `tidecomb_library_online{library="removable"} 0`) {
		t.Errorf("an offline library should report online=0:\n%s", w.Body.String())
	}
}

// TestMetricsSettingCanOnlyNarrow is the property that makes a network surface
// safe to put in a dashboard: the setting can take the endpoint away, and can
// never conjure one the deployment did not permit.
func TestMetricsSettingCanOnlyNarrow(t *testing.T) {
	ctx := context.Background()

	// With a credential configured, the setting can switch it off.
	store := mtest.Store(t)
	_, h := newServer(Options{Store: store, Token: "secret",
		MetricsToken: "scrapeme", ThumbDir: t.TempDir()})
	scrape := func() int {
		t.Helper()
		req := httptest.NewRequest("GET", "/metrics", nil)
		req.Header.Set("Authorization", "Bearer scrapeme")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	if got := scrape(); got != http.StatusOK {
		t.Fatalf("scrape = %d, want 200 before the setting is touched", got)
	}
	if err := store.SetMetricsEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got := scrape(); got != http.StatusNotFound {
		t.Errorf("scrape with the setting off = %d, want 404", got)
	}
	if err := store.SetMetricsEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if got := scrape(); got != http.StatusOK {
		t.Errorf("scrape after re-enabling = %d, want 200", got)
	}

	// With no credential, the setting cannot open it. This is the direction
	// that must never work.
	bare := mtest.Store(t)
	srv2, h2 := newServer(Options{Store: bare, Token: "secret", ThumbDir: t.TempDir()})
	srv2.hasUsers.Store(true)
	if err := bare.SetMetricsEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h2.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("the setting widened a surface the flags did not permit: %d", w.Code)
	}
}
