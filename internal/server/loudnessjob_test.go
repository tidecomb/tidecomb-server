package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// loudnessServer is a test server whose "clips" library has one unmeasured audio
// file, and whose measuring is done by measure instead of ffmpeg.
func loudnessServer(t *testing.T, measure func(ctx context.Context, lib string, onProgress func(done, total int)) (scan.LoudnessResult, error)) (*Server, http.Handler, config.Library) {
	t.Helper()
	srv, h, _, _ := newTestServer(t)
	srv.loudness.available = func(context.Context) bool { return true }
	srv.loudness.measure = func(ctx context.Context, _ *Server, lib config.Library, p func(done, total int)) (scan.LoudnessResult, error) {
		return measure(ctx, lib.ID, p)
	}
	putSong(t, srv, "clips")
	lib, err := srv.library(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	return srv, h, *lib
}

func putSong(t *testing.T, srv *Server, lib string) {
	t.Helper()
	if err := srv.store.PutFile(context.Background(), db.File{Library: lib, Path: "song.m4a", Type: "audio", Size: 1, Mtime: 1}); err != nil {
		t.Fatal(err)
	}
}

func loudnessJobs(t *testing.T, h http.Handler) []jobView {
	t.Helper()
	return slices.DeleteFunc(jobsAs(t, h, nil).Jobs, func(j jobView) bool { return j.Kind != "loudness" })
}

// The job shows progress on the Job Queue, can be cancelled there, and leaves a
// history row saying so.
func TestLoudnessJobProgressAndCancel(t *testing.T) {
	srv, h, lib := loudnessServer(t, func(ctx context.Context, _ string, p func(int, int)) (scan.LoudnessResult, error) {
		p(3, 12)
		<-ctx.Done()
		return scan.LoudnessResult{Measured: 3}, ctx.Err()
	})
	srv.startLoudness(lib, jobActor{Username: "sam"})
	waitUntil(t, func() bool { j := loudnessJobs(t, h); return len(j) == 1 && j[0].Done == 3 })
	j := loudnessJobs(t, h)[0]
	if j.ID != "loudness:clips" || j.Library != "clips" || j.Total != 12 || j.Percent != 25 || j.Phase != "" || !j.Cancellable {
		t.Errorf("job = %+v", j)
	}
	if w := adminReq(t, h, "DELETE", "/api/jobs/loudness:clips", ""); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	resp := awaitHistory(t, h, nil, "loudness")
	i := slices.IndexFunc(resp.History, func(r jobHistoryView) bool { return r.Kind == "loudness" })
	row := resp.History[i]
	var sum scan.LoudnessResult
	if err := json.Unmarshal(row.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if row.State != db.JobStateCancelled || row.StartedBy != "sam" || sum.Measured != 3 {
		t.Errorf("history = %+v, summary %+v", row, sum)
	}
}

// A scan starts the job only once it has released scanGate, so another library
// can be scanned while the files are measured (TC-0184).
func TestScanStartsLoudnessOutsideTheGate(t *testing.T) {
	inside := make(chan bool, 1)
	hold := make(chan struct{})
	defer close(hold)
	srv, h, lib := loudnessServer(t, nil)
	srv.loudness.measure = func(ctx context.Context, s *Server, _ config.Library, _ func(int, int)) (scan.LoudnessResult, error) {
		err := s.scanGate.acquire(ctx) // hangs if the scan still held it
		if err == nil {
			s.scanGate.release()
		}
		inside <- err == nil
		<-hold
		return scan.LoudnessResult{}, nil
	}
	// The scan indexes what is on disk, so the song has to be there, in a
	// library that takes audio.
	if err := os.WriteFile(filepath.Join(lib.Path, "song.m4a"), []byte("not really audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.DB().Exec(`UPDATE libraries SET type = 'mixed' WHERE id = 'clips'`); err != nil {
		t.Fatal(err)
	}
	if w := adminReq(t, h, "POST", "/api/libraries/clips/scan", ""); w.Code != http.StatusAccepted {
		t.Fatalf("scan: %d %s", w.Code, w.Body)
	}
	if !<-inside {
		t.Error("could not take scanGate while measuring")
	}
	if srv.scans.running("clips") {
		t.Error("the library still counts as scanning, which would block edits to it")
	}
}

// Two libraries are measured one after the other; the second says it is queued.
// A scan that ends while its library is being measured has the job look again.
func TestLoudnessJobsQueueAndLookAgain(t *testing.T) {
	step := make(chan struct{})
	started := make(chan string, 10)
	srv, h, lib := loudnessServer(t, func(_ context.Context, id string, p func(int, int)) (scan.LoudnessResult, error) {
		p(0, 1)
		started <- id
		<-step
		return scan.LoudnessResult{Measured: 1}, nil
	})
	addLibrary(t, srv, "more", "")
	putSong(t, srv, "more")
	more, err := srv.library(context.Background(), "more")
	if err != nil {
		t.Fatal(err)
	}
	srv.startLoudness(lib, jobActor{})
	if got := <-started; got != "clips" {
		t.Fatalf("started %s", got)
	}
	srv.startLoudness(*more, jobActor{})
	srv.startLoudness(lib, jobActor{}) // the second scan of clips
	phases := map[string]string{}
	for _, j := range loudnessJobs(t, h) {
		phases[j.Library] = j.Phase
	}
	if len(phases) != 2 || phases["clips"] != "" || phases["more"] != phaseQueued {
		t.Errorf("phases = %v", phases)
	}
	for _, want := range []string{"clips", "more"} {
		step <- struct{}{}
		if got := <-started; got != want {
			t.Fatalf("next pass was %s, want %s", got, want)
		}
	}
	step <- struct{}{}
	waitUntil(t, func() bool { return len(loudnessJobs(t, h)) == 0 })
}

// Nothing to measure, or no ffmpeg to do it with, starts no job. A failure is
// recorded as one, and removing a library stops its job and leaves no row.
func TestLoudnessJobEdges(t *testing.T) {
	block := false
	srv, h, lib := loudnessServer(t, func(ctx context.Context, _ string, _ func(int, int)) (scan.LoudnessResult, error) {
		if block {
			<-ctx.Done()
			return scan.LoudnessResult{}, ctx.Err()
		}
		return scan.LoudnessResult{}, errors.New("the database is full")
	})
	srv.loudness.available = func(context.Context) bool { return false }
	srv.startLoudness(lib, jobActor{})
	if n := len(srv.loudness.snapshot()); n != 0 {
		t.Errorf("%d jobs without ffmpeg", n)
	}
	srv.loudness.available = func(context.Context) bool { return true }
	addLibrary(t, srv, "empty", "")
	empty, _ := srv.library(context.Background(), "empty")
	srv.startLoudness(*empty, jobActor{})
	if n := len(srv.loudness.snapshot()); n != 0 {
		t.Errorf("%d jobs with nothing to measure", n)
	}

	srv.startLoudness(lib, jobActor{})
	resp := awaitHistory(t, h, nil, "loudness")
	if row := resp.History[0]; row.State != db.JobStateFailed || row.Error != "the database is full" {
		t.Errorf("history = %+v", row)
	}

	block = true
	srv.startLoudness(lib, jobActor{})
	if w := adminReq(t, h, "DELETE", "/api/libraries/clips", ""); w.Code != http.StatusOK {
		t.Fatalf("removing the library: %d %s", w.Code, w.Body)
	}
	if n := len(srv.loudness.snapshot()); n != 0 {
		t.Errorf("%d jobs after its library was removed", n)
	}
	// The gate is free again once the worker has gone, and it recorded nothing.
	if err := srv.loudness.gate.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv.loudness.gate.release()
	for _, row := range jobsAs(t, h, nil).History {
		if row.Kind == "loudness" {
			t.Errorf("a row for a removed library: %+v", row)
		}
	}
}

// The numbers reach every response built from search.Result, and the capability
// tells a client to expect them.
func TestLoudnessOnTheWire(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	i, p := -17.2, 0.0
	id := db.NewID()
	if err := srv.store.PutFile(context.Background(), db.File{ID: id, Library: "clips", Path: "song.m4a", Type: "audio", Size: 1, Mtime: 1,
		Loudness: &db.Loudness{Status: db.LoudnessMeasured, IntegratedLUFS: &i, TruePeakDBTP: &p}}); err != nil {
		t.Fatal(err)
	}
	var rec map[string]json.RawMessage
	decodeInto(t, adminReq(t, h, "GET", "/api/files/"+id, ""), &rec)
	// A peak of exactly 0 is a real answer and must not be dropped as empty.
	if got := string(rec["loudness"]); got != `{"status":"measured","integrated_lufs":-17.2,"true_peak_dbtp":0}` {
		t.Errorf("loudness = %s", got)
	}
	if !slices.Contains(capabilities, "audio.loudness") {
		t.Error("audio.loudness is not advertised")
	}
}
