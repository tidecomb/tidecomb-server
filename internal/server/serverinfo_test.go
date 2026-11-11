package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

func TestServerInfo(t *testing.T) {
	store := mtest.Store(t)
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir()})

	w := request(t, h, "GET", "/api/server-info", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/server-info = %d, body %s", w.Code, w.Body)
	}
	var info serverInfo
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}

	if len(info.Helpers) != len(helperSpecs) {
		t.Errorf("reported %d helpers, want %d", len(info.Helpers), len(helperSpecs))
	}
	byName := map[string]helperStatus{}
	for _, hs := range info.Helpers {
		byName[hs.Name] = hs
		// The reason this panel exists: a name and a boolean tell an operator
		// nothing, "what stops working" tells them why their edit did nothing.
		if hs.Enables == "" {
			t.Errorf("%s reports no explanation of what it enables", hs.Name)
		}
	}
	// ffprobe is a hard requirement of the test environment itself.
	if got := byName["ffprobe"]; !got.Found || got.Path == "" {
		t.Errorf("ffprobe should be found with a path: %+v", got)
	}
	if !byName["czkawka_cli"].Optional {
		t.Error("czkawka_cli should be reported as optional")
	}

	// Empty collections must serialize as [] and not null: a client reading
	// jobs.length would otherwise throw on a server where nothing has run yet,
	// which is every server on its first day. Checked on the raw body, since
	// unmarshalling into a struct hides the difference.
	if !strings.Contains(w.Body.String(), `"jobs":[]`) {
		t.Errorf("jobs should be an empty array, not null: %s", w.Body)
	}

	// No credential is configured beyond the admin token, so metrics are off
	// and the response says which flag turns them on rather than offering a
	// switch it must not have.
	if info.Metrics.Enabled {
		t.Error("metrics should be off without a metrics token")
	}
	if info.Metrics.Flag != "--metrics-token" {
		t.Errorf("metrics.flag = %q, want the flag that enables it", info.Metrics.Flag)
	}
}

func TestServerInfoIsAdminOnly(t *testing.T) {
	store := mtest.Store(t)
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir()})
	for _, path := range []string{"/api/server-info", "/api/server-log"} {
		if w := request(t, h, "GET", path, ""); w.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s = %d, want 401", path, w.Code)
		}
	}
}

// TestServerLogTail covers the answer to "where are the logs", which differs on
// every platform and is the reason the file exists.
func TestServerLogTail(t *testing.T) {
	dir := t.TempDir()
	closer, err := telemetry.Init(telemetry.Options{
		Level: slog.LevelInfo, DataDir: dir, Stderr: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closer.Close()
		telemetry.Init(telemetry.Options{File: telemetry.FileOff, Stderr: io.Discard})
	})

	store := mtest.Store(t)
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir()})
	for i := 0; i < 20; i++ {
		slog.Info("line", "n", i)
	}

	w := request(t, h, "GET", "/api/server-log?lines=5", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/server-log = %d, body %s", w.Code, w.Body)
	}
	lines := strings.Split(strings.TrimRight(w.Body.String(), "\n"), "\n")
	if len(lines) != 5 {
		t.Errorf("got %d lines, want the 5 requested", len(lines))
	}
	if !strings.Contains(lines[len(lines)-1], "n=19") {
		t.Errorf("the tail should end at the newest record, got %q", lines[len(lines)-1])
	}
	if w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Errorf("content type = %q", w.Header().Get("Content-Type"))
	}

	// And the path is reported, so the UI can say where it is.
	info := request(t, h, "GET", "/api/server-info", "secret")
	var got serverInfo
	if err := json.Unmarshal(info.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Log.File != filepath.Join(dir, telemetry.DefaultFileName) {
		t.Errorf("log.file = %q, want the resolved path", got.Log.File)
	}
	if got.Log.Bytes == 0 {
		t.Error("log.bytes should report the file's size")
	}
}

// TestServerLogAbsentIsNotAnError: a stderr-only server has no file to tail,
// and should say so usefully rather than 500.
func TestServerLogAbsentIsNotAnError(t *testing.T) {
	if _, err := telemetry.Init(telemetry.Options{
		File: telemetry.FileOff, Stderr: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	store := mtest.Store(t)
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir()})

	w := request(t, h, "GET", "/api/server-log", "secret")
	if w.Code != http.StatusNotFound {
		t.Errorf("log tail with no file = %d, want 404", w.Code)
	}
	if !strings.Contains(w.Body.String(), "docker logs") {
		t.Errorf("the 404 should say where the logs went instead: %s", w.Body)
	}
}

func TestProbeVersionDoesNotHang(t *testing.T) {
	// A tool that reads stdin when it does not recognize an argument must not
	// hang the settings page. `cat` with no args is exactly that shape.
	if _, err := os.Stat("/bin/cat"); err != nil {
		t.Skip("no /bin/cat")
	}
	done := make(chan string, 1)
	go func() { done <- probeVersion(t.Context(), "cat", "--definitely-not-a-flag") }()
	select {
	case <-done:
	case <-t.Context().Done():
		t.Fatal("probeVersion hung")
	}
}

// TestWhisperHelperIsRegistered pins the whisper-cli entry, which is the
// only helper for a feature that does not exist yet.
//
// It must be optional: a server without whisper-cli is not degraded, it is
// the normal case, and reporting it as MISSING would put a red row on every
// deployment that has no interest in transcription.
func TestWhisperHelperIsRegistered(t *testing.T) {
	var spec helperSpec
	for _, s := range helperSpecs {
		if s.name == "whisper-cli" {
			spec = s
		}
	}
	if spec.name == "" {
		t.Fatal("whisper-cli is not in helperSpecs")
	}
	if !spec.optional {
		t.Error("whisper-cli must be optional; a server without it is normal, not degraded")
	}
	if spec.sourceURL == "" {
		t.Error("no sourceURL; these tools are exec'd rather than linked and the panel is where an operator looks for their source")
	}
	// ⚠️ Inverted 2026-09-03, same as its counterpart in
	// internal/setup: requiring the "nothing uses it yet" wording locked in
	// a sentence rather than detecting whether it was true, so it kept
	// passing after the transcribe API made it false. It now fails if the
	// stale claim returns.
	for _, stale := range []string{"nothing uses it yet", "once that feature ships"} {
		if strings.Contains(spec.enables, stale) {
			t.Errorf("enables still carries the pre-API claim %q: %q", stale, spec.enables)
		}
	}
	if !strings.Contains(spec.enables, "transcription") {
		t.Errorf("enables no longer says what it enables: %q", spec.enables)
	}
}

// TestHelperSpecsAreWellFormed guards the table as a whole, the way
// internal/setup's registry validator guards its own.
func TestHelperSpecsAreWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range helperSpecs {
		if s.name == "" {
			t.Fatal("a helperSpec has no name")
		}
		if seen[s.name] {
			t.Errorf("duplicate helper %q", s.name)
		}
		seen[s.name] = true
		if strings.TrimSpace(s.enables) == "" {
			t.Errorf("%s has no enables text, which is the whole point of this panel", s.name)
		}
		if s.sourceURL != "" && !strings.HasPrefix(s.sourceURL, "https://") {
			t.Errorf("%s sourceURL %q is not https; it is rendered as a link", s.name, s.sourceURL)
		}
	}
}
