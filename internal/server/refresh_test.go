package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// mp4Box/truncatedMP4/wholeMP4 mirror internal/scan/integrity_test.go's
// helpers of the same name (unexported there, so duplicated rather than
// shared) — the completeness check reads nothing but box headers, so these
// synthesize the check's input directly instead of needing a real ffmpeg
// encode.
func mp4Box(typ string, declared int, body []byte) []byte {
	b := make([]byte, 8, 8+len(body))
	binary.BigEndian.PutUint32(b[0:4], uint32(declared))
	copy(b[4:8], typ)
	return append(b, body...)
}

func truncatedMP4(short int) []byte {
	body := make([]byte, 24-short)
	return mp4Box("ftyp", 32, body)
}

func wholeMP4() []byte {
	body := make([]byte, 24)
	return mp4Box("ftyp", 32, body)
}

// TestRefreshSummaryPlansEditableFiles confirms the plan splits on
// libEditable the same way setdate's does: a file in a library the caller
// cannot write is blocked, everything else is planned.
func TestRefreshSummaryPlansEditableFiles(t *testing.T) {
	h, _, id := testServer(t)
	sel := map[string]any{"selector": map[string]any{"ids": []string{id}}}

	w := postJSON(t, h, "/api/files/refresh/summary", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("summary code %d: %s", w.Code, w.Body)
	}
	var sum refreshSummaryResp
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Planned != 1 || len(sum.Items) != 1 || sum.Items[0].Status != refreshPlanned {
		t.Fatalf("summary = %+v, want one planned item", sum)
	}
}

// TestRefreshRetractsIncompleteFindingOnRepairedFile is the headline case
// this action exists for: a file already flagged media_incomplete by an
// earlier scan is replaced on disk with a whole one (as a user restoring
// from backup would do), and a manual refresh must both re-index it and
// retract the stale finding — not just leave it correct on disk with a
// diagnostics page still calling it corrupt.
func TestRefreshRetractsIncompleteFindingOnRepairedFile(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := srv.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(lib.Path, "broken.mp4")
	if err := os.WriteFile(path, truncatedMP4(10), 0o644); err != nil {
		t.Fatal(err)
	}
	f := db.File{ID: db.NewID(), Library: "clips", Path: "broken.mp4", Type: "video",
		Size: int64(len(truncatedMP4(10))), Mtime: time.Now().Unix(), LastSeen: 1, Title: "Broken"}
	if err := srv.store.PutFile(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: time.Now().Unix(), Level: db.LevelError,
		Event: db.EventMediaIncomplete, FileID: f.ID, Path: "broken.mp4",
		Detail: "found by an earlier scan",
	}}); err != nil {
		t.Fatal(err)
	}

	// The repair: replace the file with a whole one, as restoring from a
	// backup would. Same path, same record — nothing about the DB row
	// changes yet, which is the point: an ordinary scan may never revisit
	// this file if its stat happens to match, so only a direct refresh
	// finds out it's fixed.
	if err := os.WriteFile(path, wholeMP4(), 0o644); err != nil {
		t.Fatal(err)
	}

	sel := map[string]any{"selector": map[string]any{"ids": []string{f.ID}}}
	w := postJSON(t, h, "/api/files/refresh", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("apply code %d: %s", w.Code, w.Body)
	}
	var res refreshResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Updated != 1 {
		t.Fatalf("updated = %d, want 1; failed=%+v skipped=%+v", res.Updated, res.Failed, res.Skipped)
	}

	got, err := srv.store.ListEvents(ctx, "clips", db.EventFilter{Event: db.EventMediaIncomplete})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("findings = %+v, want the repaired file's finding retracted", got)
	}
}

// TestRefreshKeepsIncompleteFindingOnStillBrokenFile is the other half: a
// refresh of a file that is still truncated must not lose the finding (and
// must not report the file as failed — an incomplete file still extracts
// and indexes successfully, which is exactly why nothing else notices it).
func TestRefreshKeepsIncompleteFindingOnStillBrokenFile(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := srv.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(lib.Path, "stubborn.mp4")
	if err := os.WriteFile(path, truncatedMP4(10), 0o644); err != nil {
		t.Fatal(err)
	}
	f := db.File{ID: db.NewID(), Library: "clips", Path: "stubborn.mp4", Type: "video",
		Size: int64(len(truncatedMP4(10))), Mtime: time.Now().Unix(), LastSeen: 1, Title: "Stubborn"}
	if err := srv.store.PutFile(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.AppendEvents(ctx, []db.LibraryEvent{{
		Library: "clips", TS: time.Now().Unix(), Level: db.LevelError,
		Event: db.EventMediaIncomplete, FileID: f.ID, Path: "stubborn.mp4",
	}}); err != nil {
		t.Fatal(err)
	}

	sel := map[string]any{"selector": map[string]any{"ids": []string{f.ID}}}
	w := postJSON(t, h, "/api/files/refresh", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("apply code %d: %s", w.Code, w.Body)
	}
	var res refreshResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Updated != 1 || len(res.Failed) != 0 {
		t.Fatalf("result = %+v, want one update and no failures (incomplete is not extraction failure)", res)
	}

	got, err := srv.store.ListEvents(ctx, "clips", db.EventFilter{Event: db.EventMediaIncomplete})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("findings = %+v, want the still-broken finding kept", got)
	}
}
