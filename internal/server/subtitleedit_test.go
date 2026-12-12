package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
)

// subsOfPath re-probes a file on disk and returns its subtitle streams —
// the server-package equivalent of internal/subwrite's own subsOf test
// helper, used here to verify a write through the HTTP layer.
func subsOfPath(t *testing.T, path string) []mediainfo.SubtitleStream {
	t.Helper()
	tech, err := mediainfo.Probe(path)
	if err != nil {
		t.Fatal(err)
	}
	return tech.Subtitles
}

// addForeignSubtitleTrack muxes one subtitle track into path without our
// handler marker — standing in for a user-supplied track, same as
// internal/subwrite's own test fixture.
func addForeignSubtitleTrack(t *testing.T, path, lang, text string) {
	t.Helper()
	srt := filepath.Join(filepath.Dir(path), lang+".srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:02,000\n"+text+"\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := path + ".tmp.mp4"
	cmd := exec.Command("ffmpeg", "-v", "error", "-y", "-i", path, "-i", srt,
		"-map", "0", "-map", "1", "-c", "copy", "-c:s", "mov_text",
		"-metadata:s:s:0", "language="+lang, out)
	if o, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("adding foreign subtitle track: %v: %s", err, o)
	}
	if err := os.Rename(out, path); err != nil {
		t.Fatal(err)
	}
}

// addFourForeignSubtitleTracks mirrors the real four-track fixture
// finding 2 is built around (185cda721478f9f574f1c16f: deu, eng, spa,
// fra, all foreign).
func addFourForeignSubtitleTracks(t *testing.T, path string) {
	t.Helper()
	dir := filepath.Dir(path)
	langs := []string{"deu", "eng", "spa", "fra"}
	inputArgs := []string{"-v", "error", "-y", "-i", path}
	mapArgs := []string{"-map", "0"}
	for i, lang := range langs {
		srt := filepath.Join(dir, lang+".srt")
		text := strings.ToUpper(lang) + " cue."
		if err := os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:02,000\n"+text+"\n\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		inputArgs = append(inputArgs, "-i", srt)
		mapArgs = append(mapArgs, "-map", strconv.Itoa(i+1))
		mapArgs = append(mapArgs, "-metadata:s:s:"+strconv.Itoa(i), "language="+lang)
	}
	out := path + ".tmp.mp4"
	args := append(inputArgs, mapArgs...)
	args = append(args, "-c", "copy", "-c:s", "mov_text", out)
	cmd := exec.Command("ffmpeg", args...)
	if o, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("adding four foreign tracks: %v: %s", err, o)
	}
	if err := os.Rename(out, path); err != nil {
		t.Fatal(err)
	}
}

// subtitleEditFixture builds a server over a library holding one real MP4
// and returns the handler, its file id, and the library's on-disk path
// (so a test can re-probe the file after a write). withSubs configures
// the subtitle track(s) it starts with.
func subtitleEditFixture(t *testing.T, withSubs func(path string)) (http.Handler, string, string) {
	t.Helper()
	store := mtest.Store(t)
	lib := config.Library{ID: "lib", Name: "Lib", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	clip := mp4Fixture(t, lib.Path, "clip.mp4", 4)
	if withSubs != nil {
		withSubs(clip)
	}
	if _, err := scan.Scan(context.Background(), store, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := scan.RefreshMetadata(context.Background(), store, lib, scan.MetaOptions{}); err != nil {
		t.Fatal(err)
	}
	id, ok, err := store.FileIDByPath(context.Background(), lib.ID, "clip.mp4")
	if err != nil || !ok {
		t.Fatalf("fixture not indexed: %v", err)
	}
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
	return h, id, clip
}

func TestHandleSubtitleUpdateGatesOnKind(t *testing.T) {
	store := mtest.Store(t)
	lib := config.Library{ID: "roll", Name: "Roll", Path: t.TempDir(), Type: config.MediaTypeMixed}
	if err := store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib.Path, "IMG_1.jpg"), []byte("0123456789abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Built directly against the store, same shape mixed_test.go uses —
	// the kind gate must fire before the file is ever touched on disk.
	photo := db.File{ID: db.NewID(), Library: "roll", Path: "IMG_1.jpg",
		Type: "photo", Size: 16, Mtime: 1, LastSeen: 1, Title: "Still"}
	if err := store.PutFile(context.Background(), photo); err != nil {
		t.Fatal(err)
	}
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
	w := send(t, h, "PUT", "/api/files/"+photo.ID+"/subtitles", `{"track":0,"cues":[{"start":0,"end":1,"text":"x"}]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("subtitle edit on a photo: got %d, want 400 (body %s)", w.Code, w.Body)
	}
}

func TestHandleSubtitleUpdateBadJSON(t *testing.T) {
	h, id, _ := subtitleEditFixture(t, func(p string) {
		addForeignSubtitleTrack(t, p, "eng", "Theirs.")
	})
	w := send(t, h, "PUT", "/api/files/"+id+"/subtitles", `not json`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON: got %d, want 400 (body %s)", w.Code, w.Body)
	}
}

func TestHandleSubtitleUpdateNegativeTrack(t *testing.T) {
	h, id, _ := subtitleEditFixture(t, func(p string) {
		addForeignSubtitleTrack(t, p, "eng", "Theirs.")
	})
	w := send(t, h, "PUT", "/api/files/"+id+"/subtitles", `{"track":-1,"cues":[{"start":0,"end":1,"text":"x"}]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("negative track: got %d, want 400 (body %s)", w.Code, w.Body)
	}
}

func TestHandleSubtitleUpdateTrackOutOfRange(t *testing.T) {
	h, id, _ := subtitleEditFixture(t, func(p string) {
		addForeignSubtitleTrack(t, p, "eng", "Theirs.")
	})
	w := send(t, h, "PUT", "/api/files/"+id+"/subtitles", `{"track":5,"cues":[{"start":0,"end":1,"text":"x"}]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("out-of-range track: got %d, want 400 (body %s)", w.Code, w.Body)
	}
}

// TestHandleSubtitleUpdateRefusesForeignByDefault is the load-bearing
// invariant this stage relaxed the read/inspect gate for: a user's own
// subtitles are their data, so editing one without replace_foreign must
// be refused, and refused means untouched.
func TestHandleSubtitleUpdateRefusesForeignByDefault(t *testing.T) {
	h, id, path := subtitleEditFixture(t, func(p string) {
		addForeignSubtitleTrack(t, p, "eng", "Theirs.")
	})
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	w := send(t, h, "PUT", "/api/files/"+id+"/subtitles",
		`{"track":0,"cues":[{"start":0,"end":2,"text":"Overwritten?"}]}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("editing a foreign track without replace_foreign: got %d, want 409 (body %s)", w.Code, w.Body)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Error("the file was modified despite the refusal")
	}
}

// TestHandleSubtitleUpdateReplacesForeignWithOptIn confirms the explicit
// opt-in actually works end to end through the HTTP layer.
func TestHandleSubtitleUpdateReplacesForeignWithOptIn(t *testing.T) {
	h, id, _ := subtitleEditFixture(t, func(p string) {
		addForeignSubtitleTrack(t, p, "eng", "Theirs.")
	})
	w := send(t, h, "PUT", "/api/files/"+id+"/subtitles",
		`{"track":0,"cues":[{"start":0,"end":2,"text":"Edited."}],"replace_foreign":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("editing a foreign track with replace_foreign: got %d, want 200 (body %s)", w.Code, w.Body)
	}
}

// TestHandleSubtitleUpdateEditsOurOwnTrack: no opt-in is needed for a
// track this server wrote itself.
func TestHandleSubtitleUpdateEditsOurOwnTrack(t *testing.T) {
	h, id, _ := subtitleEditFixture(t, func(p string) {
		cues := []subwrite.Cue{{Start: 0, End: 2 * time.Second, Text: "Original."}}
		if err := subwrite.Write(context.Background(), p, cues, subwrite.Options{Language: "en"}); err != nil {
			t.Fatalf("seeding our own track: %v", err)
		}
	})
	w := send(t, h, "PUT", "/api/files/"+id+"/subtitles",
		`{"track":0,"cues":[{"start":0,"end":3,"text":"Corrected."}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("editing our own track: got %d, want 200 (body %s)", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), `"subtitles"`) {
		t.Errorf("response does not carry the refreshed record: %s", w.Body)
	}
}

// TestHandleSubtitleUpdateFourTrackRoundTrip is the end-to-end version of
// the trap finding 2 describes: editing one track over HTTP must leave
// every sibling subtitle track intact.
func TestHandleSubtitleUpdateFourTrackRoundTrip(t *testing.T) {
	h, id, path := subtitleEditFixture(t, func(p string) {
		addFourForeignSubtitleTracks(t, p)
	})

	w := send(t, h, "PUT", "/api/files/"+id+"/subtitles",
		`{"track":1,"cues":[{"start":0,"end":2,"text":"Edited English."}],"replace_foreign":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("editing track 1 of 4: got %d, want 200 (body %s)", w.Code, w.Body)
	}

	subs := subsOfPath(t, path)
	if len(subs) != 4 {
		t.Fatalf("got %d subtitle tracks after editing one, want 4 (a sibling was destroyed): %+v", len(subs), subs)
	}
	gotLangs := map[string]bool{}
	for _, s := range subs {
		gotLangs[s.Language] = true
	}
	for _, want := range []string{"deu", "eng", "spa", "fra"} {
		if !gotLangs[want] {
			t.Errorf("language %q missing after the edit; got %+v", want, subs)
		}
	}
}

func TestHandleSubtitleDeleteGatesOnKind(t *testing.T) {
	store := mtest.Store(t)
	lib := config.Library{ID: "roll", Name: "Roll", Path: t.TempDir(), Type: config.MediaTypeMixed}
	if err := store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib.Path, "IMG_1.jpg"), []byte("0123456789abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	photo := db.File{ID: db.NewID(), Library: "roll", Path: "IMG_1.jpg",
		Type: "photo", Size: 16, Mtime: 1, LastSeen: 1, Title: "Still"}
	if err := store.PutFile(context.Background(), photo); err != nil {
		t.Fatal(err)
	}
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
	w := send(t, h, "DELETE", "/api/files/"+photo.ID+"/subtitles?track=0", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("subtitle delete on a photo: got %d, want 400 (body %s)", w.Code, w.Body)
	}
}

func TestHandleSubtitleDeleteMissingTrackParam(t *testing.T) {
	h, id, _ := subtitleEditFixture(t, func(p string) {
		addForeignSubtitleTrack(t, p, "eng", "Theirs.")
	})
	w := send(t, h, "DELETE", "/api/files/"+id+"/subtitles", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing track param: got %d, want 400 (body %s)", w.Code, w.Body)
	}
}

func TestHandleSubtitleDeleteNegativeTrack(t *testing.T) {
	h, id, _ := subtitleEditFixture(t, func(p string) {
		addForeignSubtitleTrack(t, p, "eng", "Theirs.")
	})
	w := send(t, h, "DELETE", "/api/files/"+id+"/subtitles?track=-1", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("negative track: got %d, want 400 (body %s)", w.Code, w.Body)
	}
}

func TestHandleSubtitleDeleteTrackOutOfRange(t *testing.T) {
	h, id, _ := subtitleEditFixture(t, func(p string) {
		addForeignSubtitleTrack(t, p, "eng", "Theirs.")
	})
	w := send(t, h, "DELETE", "/api/files/"+id+"/subtitles?track=5", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("out-of-range track: got %d, want 400 (body %s)", w.Code, w.Body)
	}
}

// TestHandleSubtitleDeleteRemovesForeignTrackWithoutOptIn is the HTTP-
// layer pin of subwrite.DeleteTrack's "no foreign gate" design decision —
// the opposite of TestHandleSubtitleUpdateRefusesForeignByDefault's 409.
func TestHandleSubtitleDeleteRemovesForeignTrackWithoutOptIn(t *testing.T) {
	h, id, path := subtitleEditFixture(t, func(p string) {
		addForeignSubtitleTrack(t, p, "eng", "Theirs.")
	})
	w := send(t, h, "DELETE", "/api/files/"+id+"/subtitles?track=0", "")
	if w.Code != http.StatusOK {
		t.Fatalf("deleting a foreign track without an opt-in: got %d, want 200 (body %s)", w.Code, w.Body)
	}
	if got := subsOfPath(t, path); len(got) != 0 {
		t.Fatalf("got %d subtitle tracks after deleting the only one, want 0", len(got))
	}
}

// TestHandleSubtitleDeleteFourTrackLeavesSiblingsIntact is the end-to-end
// version of the trap finding 2 describes, for delete rather than update.
func TestHandleSubtitleDeleteFourTrackLeavesSiblingsIntact(t *testing.T) {
	h, id, path := subtitleEditFixture(t, func(p string) {
		addFourForeignSubtitleTracks(t, p)
	})

	w := send(t, h, "DELETE", "/api/files/"+id+"/subtitles?track=1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("deleting track 1 of 4: got %d, want 200 (body %s)", w.Code, w.Body)
	}

	subs := subsOfPath(t, path)
	if len(subs) != 3 {
		t.Fatalf("got %d subtitle tracks after deleting one, want 3 (a sibling was destroyed): %+v", len(subs), subs)
	}
	gotLangs := map[string]bool{}
	for _, s := range subs {
		gotLangs[s.Language] = true
	}
	for _, want := range []string{"deu", "spa", "fra"} {
		if !gotLangs[want] {
			t.Errorf("language %q missing after the delete; got %+v", want, subs)
		}
	}
	if gotLangs["eng"] {
		t.Errorf("deleted track (eng) still present: %+v", subs)
	}
}

// TestHandleSubtitleDeleteResponseCarriesRefreshedRecord: the frontend
// depends on the response body's subtitles field reflecting the new,
// shorter list without a second fetch.
func TestHandleSubtitleDeleteResponseCarriesRefreshedRecord(t *testing.T) {
	h, id, _ := subtitleEditFixture(t, func(p string) {
		addFourForeignSubtitleTracks(t, p)
	})
	w := send(t, h, "DELETE", "/api/files/"+id+"/subtitles?track=1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("delete: got %d, want 200 (body %s)", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), `"subtitles"`) {
		t.Errorf("response does not carry the refreshed record: %s", w.Body)
	}
	if strings.Contains(w.Body.String(), `"eng"`) {
		t.Errorf("response still lists the deleted track's language: %s", w.Body)
	}
}

// TestHandleSubtitleDeleteLastTrackClearsSubtitles is the case the
// frontend's "no tracks remain → back to details" behavior depends on.
func TestHandleSubtitleDeleteLastTrackClearsSubtitles(t *testing.T) {
	h, id, path := subtitleEditFixture(t, func(p string) {
		addForeignSubtitleTrack(t, p, "eng", "Theirs.")
	})
	w := send(t, h, "DELETE", "/api/files/"+id+"/subtitles?track=0", "")
	if w.Code != http.StatusOK {
		t.Fatalf("deleting the only track: got %d, want 200 (body %s)", w.Code, w.Body)
	}
	if got := subsOfPath(t, path); len(got) != 0 {
		t.Fatalf("got %d subtitle tracks on disk after deleting the only one, want 0", len(got))
	}
}

func TestHandleSubtitleAddGatesOnKind(t *testing.T) {
	store := mtest.Store(t)
	lib := config.Library{ID: "roll", Name: "Roll", Path: t.TempDir(), Type: config.MediaTypeMixed}
	if err := store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	photo := db.File{ID: db.NewID(), Library: "roll", Path: "IMG_1.jpg",
		Type: "photo", Size: 16, Mtime: 1, LastSeen: 1, Title: "Still"}
	if err := store.PutFile(context.Background(), photo); err != nil {
		t.Fatal(err)
	}
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
	w := send(t, h, "POST", "/api/files/"+photo.ID+"/subtitles", `{"language":"en","cues":[{"start":0,"end":1,"text":"x"}]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("subtitle add on a photo: got %d, want 400 (body %s)", w.Code, w.Body)
	}
}

// TestHandleSubtitleAddRefusals: a malformed body and an empty cue list
// are the caller's to fix (400), and leave the file untouched.
func TestHandleSubtitleAddRefusals(t *testing.T) {
	h, id, path := subtitleEditFixture(t, nil)
	for name, body := range map[string]string{
		"bad JSON":   `not json`,
		"no cues":    `{"language":"en","cues":[]}`,
		"blank cues": `{"language":"en","cues":[{"start":0,"end":1,"text":"  "}]}`,
		"bad offset": `{"language":"en","cues":[{"start":-1,"end":1,"text":"x"}]}`,
	} {
		if w := send(t, h, "POST", "/api/files/"+id+"/subtitles", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (body %s)", name, w.Code, w.Body)
		}
	}
	if got := subsOfPath(t, path); len(got) != 0 {
		t.Fatalf("a refused add left %d subtitle tracks", len(got))
	}
}

// TestHandleSubtitleAddAppendsOurTrack: a new track lands last, marked as
// ours with the requested language, and the user's own track beside it is
// kept. The response is the refreshed record, already listing both.
func TestHandleSubtitleAddAppendsOurTrack(t *testing.T) {
	h, id, path := subtitleEditFixture(t, func(p string) {
		addForeignSubtitleTrack(t, p, "deu", "Theirs.")
	})
	w := send(t, h, "POST", "/api/files/"+id+"/subtitles",
		`{"language":"en","cues":[{"start":0,"end":1.5,"text":"Hello."}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("add: got %d, want 200 (body %s)", w.Code, w.Body)
	}
	var rec struct {
		Subtitles []db.SubtitleTrack `json:"subtitles"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	if len(rec.Subtitles) != 2 {
		t.Fatalf("response lists %d tracks, want 2: %+v", len(rec.Subtitles), rec.Subtitles)
	}
	if first, last := rec.Subtitles[0], rec.Subtitles[1]; first.Ours || first.Language != "deu" ||
		!last.Ours || last.Language != "eng" || last.Index != 1 {
		t.Errorf("tracks = %+v, want foreign deu then ours eng at index 1", rec.Subtitles)
	}
	if subs := subsOfPath(t, path); len(subs) != 2 || !subwrite.IsOurs(subs[1].Handler) {
		t.Errorf("on disk: %+v", subs)
	}
}

// TestHandleSubtitleAddImportedStaysTheirs: an imported subtitle file is the
// user's data, so its track is not marked as ours and a later transcribe
// refuses to replace it.
func TestHandleSubtitleAddImportedStaysTheirs(t *testing.T) {
	h, id, path := subtitleEditFixture(t, nil)
	w := send(t, h, "POST", "/api/files/"+id+"/subtitles",
		`{"language":"en","imported":true,"cues":[{"start":0,"end":1.5,"text":"Hello."}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("import: got %d, want 200 (body %s)", w.Code, w.Body)
	}
	subs := subsOfPath(t, path)
	if len(subs) != 1 || subwrite.IsOurs(subs[0].Handler) || subs[0].Language != "eng" {
		t.Fatalf("on disk: %+v, want one foreign eng track", subs)
	}
}
