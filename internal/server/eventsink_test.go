package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// sinkFixture gives a store with two libraries: one recording diagnostics and
// one that has opted out.
func sinkFixture(t *testing.T) *db.Store {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()
	for _, lib := range []config.Library{
		{ID: "clips", Name: "Clips", Path: t.TempDir(), Type: config.MediaTypeVideo},
		{ID: "quiet", Name: "Quiet", Path: t.TempDir(), Type: config.MediaTypeVideo,
			Diagnostics: config.DiagnosticsOff},
	} {
		if err := s.CreateLibrary(ctx, &lib); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func eventsFor(t *testing.T, store *db.Store, library string) []db.LibraryEvent {
	t.Helper()
	got, err := store.ListEvents(context.Background(), library, db.EventFilter{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestEventSinkBatches is the requirement that keeps a failure storm cheap: a
// bulk operation failing on every file must not become a transaction per file.
// Correctness is observable (every row lands); the batching is asserted by the
// batch size the sink is built with, so this covers the drain path that would
// otherwise lose the tail.
func TestEventSinkBatches(t *testing.T) {
	store := sinkFixture(t)
	sink := newEventSink(context.Background(), store)
	r := telemetry.NewReporter(sink)

	const n = eventBatch*2 + 37 // deliberately not a whole number of batches
	for i := 0; i < n; i++ {
		r.Report(context.Background(), telemetry.Signal{
			Event: telemetry.EventWriteFailed, Library: "clips",
			Path: "a.mp4", Err: errors.New("nope"),
		})
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
	if got := eventsFor(t, store, "clips"); len(got) != n {
		t.Errorf("recorded %d events, want %d — the partial final batch is the one that gets lost", len(got), n)
	}
}

// TestEventSinkWritesWhatArrivesAfterCancel is the order Server.Close uses: it
// cancels the server's context, then waits for the scheduler (a job failing on
// the way down reports from there), then closes the sink. Cancelling must not
// stop the sink from writing what it holds or what arrives afterwards; only
// Close does. A sink that wrote under the cancelled context dropped both rows
// and logged "recording events ... context canceled" on every shutdown.
func TestEventSinkWritesWhatArrivesAfterCancel(t *testing.T) {
	store := sinkFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	sink := newEventSink(ctx, store)
	r := telemetry.NewReporter(sink)
	report := func() {
		r.Report(context.Background(), telemetry.Signal{
			Event: telemetry.EventWriteFailed, Library: "clips",
			Path: "a.mp4", Err: errors.New("nope"),
		})
	}

	report() // waiting for its batch when the server is told to stop
	cancel()
	time.Sleep(50 * time.Millisecond) // let a sink that gives up on cancel do so
	report()                          // reported during shutdown
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
	if got := eventsFor(t, store, "clips"); len(got) != 2 {
		t.Errorf("recorded %d events, want 2: a shutdown must not lose the events still queued", len(got))
	}
}

// TestEventSinkHonoursDiagnosticsOff: "off" means no history, and it must not
// take the rest of the batch down with it.
func TestEventSinkHonoursDiagnosticsOff(t *testing.T) {
	store := sinkFixture(t)
	sink := newEventSink(context.Background(), store)
	r := telemetry.NewReporter(sink)

	for _, lib := range []string{"clips", "quiet", "clips"} {
		r.Report(context.Background(), telemetry.Signal{
			Event: telemetry.EventDeleteFailed, Library: lib, Path: "x.mp4",
		})
	}
	// A server-wide Signal has no library to opt out, and must still land.
	r.Report(context.Background(), telemetry.Signal{
		Event: telemetry.EventJobFailed, Detail: "session_sweep",
		Err: errors.New("locked"),
	})
	sink.Close()

	if got := eventsFor(t, store, "clips"); len(got) != 2 {
		t.Errorf("clips recorded %d events, want 2", len(got))
	}
	if got := eventsFor(t, store, "quiet"); len(got) != 0 {
		t.Errorf("a library with diagnostics off recorded %d events, want 0", len(got))
	}
	global := eventsFor(t, store, db.GlobalScope)
	if len(global) != 1 {
		t.Fatalf("server-wide events recorded %d, want 1", len(global))
	}
	if global[0].Event != telemetry.EventJobFailed {
		t.Errorf("event = %q, want %q", global[0].Event, telemetry.EventJobFailed)
	}
	// The detail a user reads should carry the underlying message.
	if global[0].Detail != "session_sweep: locked" {
		t.Errorf("detail = %q, want the Signal's words and the error", global[0].Detail)
	}
}

// TestReportWithoutEventNameOnlyLogs: an empty Event is the line between a
// developer detail and something a user can act on, and it must not put rows
// in a table the user reads.
func TestReportWithoutEventNameOnlyLogs(t *testing.T) {
	store := sinkFixture(t)
	sink := newEventSink(context.Background(), store)
	r := telemetry.NewReporter(sink)

	r.Report(context.Background(), telemetry.Signal{
		Library: "clips", Detail: "reindexing failed", Err: errors.New("boom"),
	})
	sink.Close()
	if got := eventsFor(t, store, "clips"); len(got) != 0 {
		t.Errorf("a Signal with no event name recorded %d rows, want 0", len(got))
	}
}

// TestWriteEventDistinguishesATornWrite: the two failures need different words
// for the user — one means try again, the other means restore from a backup.
func TestWriteEventDistinguishesATornWrite(t *testing.T) {
	if got := writeEvent(errors.New("permission denied")); got != telemetry.EventWriteFailed {
		t.Errorf("ordinary failure = %q, want %q", got, telemetry.EventWriteFailed)
	}
	torn := fmt.Errorf("%w: clip.mp4 now ends 987 bytes early", tagwrite.ErrTorn)
	if got := writeEvent(torn); got != telemetry.EventWriteTorn {
		t.Errorf("torn write = %q, want %q", got, telemetry.EventWriteTorn)
	}
}

// TestGlobalEventRetention: server-wide events have no library row to
// configure them, so they would be the one thing in this table nothing trims.
func TestGlobalEventRetention(t *testing.T) {
	store := mtest.Store(t)
	ctx := context.Background()

	old := time.Now().AddDate(0, 0, -(config.DefaultLogMaxAgeDays + 5)).Unix()
	if err := store.AppendEvents(ctx, []db.LibraryEvent{
		{Library: db.GlobalScope, TS: old, Level: db.LevelError, Event: telemetry.EventJobFailed},
		{Library: db.GlobalScope, TS: time.Now().Unix(), Level: db.LevelError, Event: telemetry.EventJobFailed},
	}); err != nil {
		t.Fatal(err)
	}
	maxEntries, olderThan := globalEventRetention()
	if _, err := store.ApplyEventRetention(ctx, db.GlobalScope, maxEntries, olderThan); err != nil {
		t.Fatal(err)
	}
	got, err := store.ListEvents(ctx, db.GlobalScope, db.EventFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Errorf("kept %d server-wide events, want 1 (the aged one should go)", len(got))
	}
}
