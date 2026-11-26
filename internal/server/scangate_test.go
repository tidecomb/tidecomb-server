package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// The gate admits waiters strictly in arrival order, and a waiter whose
// context ends leaves the line without taking or stranding a turn.
func TestScanGateFIFO(t *testing.T) {
	var g scanGate
	ctx := context.Background()
	if err := g.acquire(ctx); err != nil {
		t.Fatal(err)
	}

	order := make(chan int, 3)
	quit, cancel := context.WithCancel(ctx)
	for i := 0; i < 3; i++ {
		c := ctx
		if i == 1 {
			c = quit // gives up before its turn
		}
		go func(i int, c context.Context) {
			if err := g.acquire(c); err != nil {
				order <- -i
				return
			}
			order <- i
			g.release()
		}(i, c)
		// Let each goroutine join the line before the next one does.
		waitUntil(t, func() bool {
			g.mu.Lock()
			defer g.mu.Unlock()
			return len(g.waiters) == i+1
		})
	}
	cancel()
	if got := <-order; got != -1 {
		t.Fatalf("first out = %d, want the cancelled waiter (-1)", got)
	}
	g.release()
	for _, want := range []int{0, 2} {
		if got := <-order; got != want {
			t.Fatalf("got turn %d, want %d", got, want)
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy || len(g.waiters) != 0 {
		t.Errorf("gate left busy=%v waiters=%d, want free", g.busy, len(g.waiters))
	}
}

// A second library's scan is accepted while another holds the gate, reports
// itself queued, keeps its library busy (a delete is refused), shows as
// queued in the Job Queue, and runs once the gate frees (TC-0184).
func TestScansQueueBehindRunningScan(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	addLibrary(t, srv, "more", "")

	// Stand in for a long scan holding the gate.
	if err := srv.scanGate.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"clips", "more"} {
		if w := adminReq(t, h, "POST", "/api/libraries/"+id+"/scan", ""); w.Code != http.StatusAccepted {
			t.Fatalf("scan %s: %d %s", id, w.Code, w.Body)
		}
	}
	for _, id := range []string{"clips", "more"} {
		waitUntil(t, func() bool {
			j, _ := srv.scans.status(id)
			return j.State == scanStateRunning && j.Phase == phaseQueued
		})
	}

	if w := adminReq(t, h, "POST", "/api/libraries/more/scan", ""); w.Code != http.StatusConflict {
		t.Errorf("second scan of a queued library: %d, want 409", w.Code)
	}
	if w := adminReq(t, h, "DELETE", "/api/libraries/more", ""); w.Code != http.StatusConflict {
		t.Errorf("delete of a queued library: %d, want 409", w.Code)
	}
	queued := 0
	for _, j := range jobsAs(t, h, nil).Jobs {
		if j.Kind == "scan" && j.Phase == phaseQueued {
			queued++
		}
	}
	if queued != 2 {
		t.Errorf("job queue shows %d queued scans, want 2", queued)
	}

	srv.scanGate.release()
	for _, id := range []string{"clips", "more"} {
		waitUntil(t, func() bool {
			j, _ := srv.scans.status(id)
			return j.State == scanStateIdle
		})
		if j, _ := srv.scans.status(id); j.Error != "" || j.Result == nil {
			t.Errorf("%s finished with error %q result %+v", id, j.Error, j.Result)
		}
	}
}

// A scan still waiting when the server shuts down ends with an error and no
// result: it never reached the walk.
func TestQueuedScanEndsAtShutdown(t *testing.T) {
	srv, _, _, _ := newTestServer(t)
	if err := srv.scanGate.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer srv.scanGate.release()

	lib, err := srv.library(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.scans.begin("clips", scan.SelectPending, scheduledActor); !ok {
		t.Fatal("could not begin")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.run(ctx, *lib, scan.SelectPending) }()
	waitUntil(t, func() bool {
		j, _ := srv.scans.status("clips")
		return j.Phase == phaseQueued
	})
	cancel()
	if err := <-done; err == nil {
		t.Fatal("run returned nil after shutdown while queued")
	}
	j, _ := srv.scans.status("clips")
	if j.State != scanStateIdle || j.Error == "" || j.Result != nil {
		t.Errorf("job = %+v, want idle with an error and no result", j)
	}
}

// waitUntil polls cond for up to five seconds.
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
