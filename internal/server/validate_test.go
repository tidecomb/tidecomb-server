package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// TestValidateSelection runs Validate over a batch: a whole file stays
// unchanged, a truncated one is reported (and raises media_incomplete), a
// replaced one is re-read, and a previously flagged file that is now whole
// has its finding retracted.
func TestValidateSelection(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := srv.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}

	// put indexes content at rel with a witness and signature matching it,
	// as a completed scan would leave it.
	put := func(rel string, content []byte) string {
		abs := filepath.Join(lib.Path, rel)
		if err := os.WriteFile(abs, content, 0o644); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(abs)
		if err != nil {
			t.Fatal(err)
		}
		sig, err := scan.ContentSignature(abs)
		if err != nil {
			t.Fatal(err)
		}
		mt, sz := st.ModTime().Unix(), st.Size()
		f := db.File{ID: db.NewID(), Library: "clips", Path: rel, Type: "video",
			Size: sz, Mtime: mt, MetaMtime: &mt, MetaSize: &sz, Csig: sig, LastSeen: 1}
		if err := srv.store.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
		return f.ID
	}
	whole := put("whole.mp4", wholeMP4())
	broken := put("broken.mp4", truncatedMP4(10))
	replaced := put("replaced.mp4", wholeMP4())
	repaired := put("repaired.mp4", wholeMP4())
	if err := srv.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: time.Now().Unix(), Level: db.LevelError,
		Event: db.EventMediaIncomplete, FileID: repaired, Path: "repaired.mp4",
		Detail: "found by an earlier scan",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib.Path, "replaced.mp4"),
		append(wholeMP4(), mp4Box("free", 16, make([]byte, 8))...), 0o644); err != nil {
		t.Fatal(err)
	}

	sel := map[string]any{"selector": map[string]any{"ids": []string{whole, broken, replaced, repaired}}}
	if w := postJSON(t, h, "/api/files/validate/summary", "secret", sel); w.Code != http.StatusOK {
		t.Fatalf("summary code %d: %s", w.Code, w.Body)
	}
	w := postJSON(t, h, "/api/files/validate", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("validate code %d: %s", w.Code, w.Body)
	}
	var res validateResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Requested != 4 || res.Unchanged != 3 || res.Changed != 1 || len(res.Failed) != 0 {
		t.Fatalf("result = %+v, want 4 requested, 3 unchanged, 1 changed", res)
	}
	if len(res.Incomplete) != 1 || res.Incomplete[0].ID != broken || res.Incomplete[0].Missing != 10 {
		t.Fatalf("incomplete = %+v, want just broken.mp4 short by 10", res.Incomplete)
	}

	events, err := srv.store.ListEvents(ctx, "clips", db.EventFilter{Event: db.EventMediaIncomplete})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].FileID != broken {
		t.Fatalf("findings = %+v, want only broken.mp4 (repaired.mp4's retracted)", events)
	}
}
