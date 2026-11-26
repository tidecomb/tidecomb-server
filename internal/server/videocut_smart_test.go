package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
)

// smartCutProfileFixture stores one encoding profile for the smart cut
// tests below, mirroring encodeApplyServer's identical helper.
func smartCutProfileFixture(t *testing.T, srv *Server) string {
	t.Helper()
	profile := db.EncodingProfile{Name: "Smart cut test", CRF: 22, AudioBitrate: "128k"}
	if err := srv.store.CreateEncodingProfile(context.Background(), &profile); err != nil {
		t.Fatal(err)
	}
	return profile.ID
}

// TestSmartCutCRFDecoupledFromEncodeprofile pins the exact numbers
// smartCutCRF resolves to — its own private, frozen copy of the old
// encodeprofile.Quality.CRF table, kept independent of that package (which
// no longer has Quality at all) so the Profile CRUD's own representation
// can change again without ever touching Smart Cut. See the encode UI
// overhaul tracker item's decoupling finding.
func TestSmartCutCRFDecoupledFromEncodeprofile(t *testing.T) {
	cases := []struct {
		quality string
		codec   encodeprofile.Codec
		want    int
	}{
		{"high", encodeprofile.CodecH265, 22},
		{"medium", encodeprofile.CodecH265, 28},
		{"low", encodeprofile.CodecH265, 32},
		{"", encodeprofile.CodecH265, 28},
		{"high", encodeprofile.CodecH264, 18},
		{"medium", encodeprofile.CodecH264, 23},
		{"low", encodeprofile.CodecH264, 28},
		{"", encodeprofile.CodecH264, 23},
		{"", "", 28}, // empty codec resolves like h265 (encodeprofile.DefaultCodec)
	}
	for _, c := range cases {
		got, err := smartCutCRF(c.quality, c.codec)
		if err != nil {
			t.Errorf("smartCutCRF(%q, %q) error: %v", c.quality, c.codec, err)
			continue
		}
		if got != c.want {
			t.Errorf("smartCutCRF(%q, %q) = %d, want %d", c.quality, c.codec, got, c.want)
		}
	}
	if _, err := smartCutCRF("ultra", encodeprofile.CodecH265); err == nil {
		t.Error("smartCutCRF(\"ultra\", ...) should error, not silently coerce to a default")
	}
}

// TestCutSmartAllowsOffKeyframeEnds is the point of the whole feature: a
// plain cut with this exact start would 422 (TestCutRejectsOffKeyframeStart
// covers that), but a smart cut succeeds — and the response reflects the
// requested frame-exact range, not a snapped one.
func TestCutSmartAllowsOffKeyframeEnds(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id, abs, times := cutFixture(t, srv, "smartcut.mp4", 8)
	if len(times) < 4 {
		t.Fatalf("fixture needs at least 4 keyframes (0, 1.5, 3.0, 5.0): %v", times)
	}
	profileID := smartCutProfileFixture(t, srv)

	// 1.0 sits between the forced keyframes at 0 and 1.5; 4.0 sits between
	// 3.0 and 5.0 — off-keyframe at both ends, with a real lossless middle
	// between 1.5 and 3.0.
	start, end := 1.0, 4.0
	before, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}

	w := send(t, h, "POST", "/api/files/"+id+"/cut",
		fmt.Sprintf(`{"start":%v,"end":%v,"smart":true,"profile_id":%q}`, start, end, profileID))
	if w.Code != http.StatusAccepted {
		t.Fatalf("smart cut: %d %s", w.Code, w.Body)
	}
	waitForCut(t, h, id)

	w = send(t, h, "GET", "/api/files/"+id, "")
	if w.Code != http.StatusOK {
		t.Fatalf("fetching the result: %d %s", w.Code, w.Body)
	}
	var rec struct {
		ID       string  `json:"id"`
		Duration float64 `json:"duration"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if rec.ID != id {
		t.Errorf("response id = %q, want the original id %q (in-place cut must not change it)", rec.ID, id)
	}
	want := end - start
	if d := rec.Duration - want; d > 0.75 || d < -0.75 {
		t.Errorf("response duration = %v, want close to %v (a frame-exact request)", rec.Duration, want)
	}

	after, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) >= len(before) {
		t.Errorf("file at the original path (%d bytes) should be smaller than before the cut (%d bytes)", len(after), len(before))
	}
	trashed := filepath.Join(filepath.Dir(abs), ".tc-trash", "smartcut.mp4")
	if _, err := os.Stat(trashed); err != nil {
		t.Errorf("original should be retired into .tc-trash: %v", err)
	}
}

// TestCutSmartQualityOverrideResolvesLikeBefore confirms the request's
// literal "quality" wire override (still "high"/"medium"/"low" — Smart
// Cut's wire contract is unchanged by the encode UI overhaul's retirement
// of encodeprofile.Quality) still resolves and drives a real re-encode,
// now through this package's own private smartCutCRF instead of the
// deleted encodeprofile.ParseQuality. Regression coverage for exactly the
// decoupling that tracker item made: the override path, not just the
// stored-profile-default fallback TestCutSmartAllowsOffKeyframeEnds
// already exercises.
func TestCutSmartQualityOverrideResolvesLikeBefore(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id, abs, times := cutFixture(t, srv, "smartcutoverride.mp4", 8)
	if len(times) < 4 {
		t.Fatalf("fixture needs at least 4 keyframes (0, 1.5, 3.0, 5.0): %v", times)
	}
	profileID := smartCutProfileFixture(t, srv)

	start, end := 1.0, 4.0
	w := send(t, h, "POST", "/api/files/"+id+"/cut",
		fmt.Sprintf(`{"start":%v,"end":%v,"smart":true,"profile_id":%q,"quality":"medium","audio_bitrate":"160k"}`,
			start, end, profileID))
	if w.Code != http.StatusAccepted {
		t.Fatalf("smart cut with quality/audio_bitrate override: %d %s", w.Code, w.Body)
	}
	waitForCut(t, h, id)

	after, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) == 0 {
		t.Error("cut result should not be empty")
	}
}

// TestCutSmartRequiresProfileID confirms a smart cut with no profile_id is
// a 400, not a panic or a cut that silently picks some default recipe —
// there is no such thing as a profile-less smart cut.
func TestCutSmartRequiresProfileID(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id, _, _ := cutFixture(t, srv, "noprofile.mp4", 8)

	w := send(t, h, "POST", "/api/files/"+id+"/cut", `{"start":1.0,"end":4.0,"smart":true}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("smart cut with no profile_id: %d %s, want 400", w.Code, w.Body)
	}
}

// TestCutSmartRejectsUnknownProfile confirms a profile_id naming no stored
// profile is a 404, and — the point of the assertion below — that nothing
// was touched: an unresolvable profile must fail before any ffmpeg pass.
func TestCutSmartRejectsUnknownProfile(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id, abs, _ := cutFixture(t, srv, "badprofile.mp4", 8)
	before, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}

	w := send(t, h, "POST", "/api/files/"+id+"/cut",
		`{"start":1.0,"end":4.0,"smart":true,"profile_id":"does-not-exist"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("smart cut with unknown profile_id: %d %s, want 404", w.Code, w.Body)
	}
	after, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("a refused smart cut must leave the source byte-identical")
	}
}
