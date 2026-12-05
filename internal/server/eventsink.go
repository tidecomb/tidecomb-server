package server

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// Sizing for the event sink.
//
// eventBatch matches the scan recorder's flush size for the same reason: a
// failure storm arrives from many goroutines at once, and AppendEvents writes
// N rows in one transaction, so batching is what keeps a 5,000-file bulk
// failure from becoming 5,000 commits.
//
// eventLinger bounds how long a lone failure waits to be visible. Two seconds
// is under the time it takes a user to look, and it means the common case —
// one failed edit — is one small write rather than a write per handler.
//
// eventQueue is deliberately shallow. It is a shock absorber, not a spool: if
// the writer cannot keep up, the right answer is to drop events rather than
// grow memory or block a request handler, because the log tier already has
// every one of them.
const (
	eventBatch  = 100
	eventLinger = 2 * time.Second
	eventQueue  = 1024
)

// eventSink writes Signals into library_events, off the request path.
//
// Off the request path is a requirement, not a nicety: SQLite has one writer,
// and every write transaction waits for it (BEGIN IMMEDIATE, up to
// busy_timeout — see db.Open). A handler that wrote an event inline would
// stall behind a scan or a conversion at exactly the moment things are
// already going wrong.
//
// Only Close stops it. Cancelling ctx does not: Server.Close cancels the
// server's context first, then waits for the scheduler (a job failing on the
// way down reports from there), then closes the sink, so a sink that gave up on
// the cancel would drop what is still queued and what those last jobs report.
// Its writes are likewise made without the cancel (each bounded by its own
// timeout), or every shutdown would log "context canceled" and keep nothing.
type eventSink struct {
	store *db.Store
	ctx   context.Context // only for its values; see above

	ch   chan telemetry.Signal
	done chan struct{}

	// dropped counts Signals discarded because the queue was full, reported
	// once on close rather than per drop — a flood must not become a second
	// flood of complaints about the first.
	dropped atomic.Int64
}

func newEventSink(ctx context.Context, store *db.Store) *eventSink {
	s := &eventSink{
		store: store,
		ctx:   ctx,
		ch:    make(chan telemetry.Signal, eventQueue),
		done:  make(chan struct{}),
	}
	go s.run()
	return s
}

// Record queues a Signal. Never blocks and never fails: a full queue drops,
// because the Signal is already in the log and losing a duplicate is better
// than stalling a media write behind a database.
func (s *eventSink) Record(sig telemetry.Signal) {
	select {
	case s.ch <- sig:
	default:
		s.dropped.Add(1)
	}
}

// run accumulates Signals and writes them in batches.
func (s *eventSink) run() {
	defer close(s.done)
	timer := time.NewTimer(eventLinger)
	defer timer.Stop()
	if !timer.Stop() {
		<-timer.C // start idle; the timer only runs while something is buffered
	}

	var buf []telemetry.Signal
	flush := func() {
		if len(buf) == 0 {
			return
		}
		s.write(buf)
		buf = buf[:0]
	}

	for {
		select {
		case sig, ok := <-s.ch:
			if !ok {
				flush()
				return
			}
			if len(buf) == 0 {
				timer.Reset(eventLinger)
			}
			buf = append(buf, sig)
			if len(buf) >= eventBatch {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				flush()
			}
		case <-timer.C:
			flush()
		}
	}
}

// write turns a batch into rows, dropping the ones whose library has
// diagnostics switched off.
//
// The opt-out is honoured here rather than at Record because it needs the
// library's config, and a database read per Signal on the request path is
// exactly what this type exists to avoid. Batches carry one or two libraries
// in practice, so this is a lookup per flush, not per event.
func (s *eventSink) write(batch []telemetry.Signal) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 10*time.Second)
	defer cancel()

	records := make(map[string]bool, 2) // library -> diagnostics enabled
	events := make([]db.LibraryEvent, 0, len(batch))
	for _, sig := range batch {
		if sig.Library != "" {
			enabled, seen := records[sig.Library]
			if !seen {
				// A library that cannot be read is recorded rather than
				// dropped: losing the evidence of a failure because the thing
				// that failed was the database is the wrong way to be wrong.
				enabled = true
				if lib, err := s.store.GetLibrary(ctx, sig.Library); err == nil {
					enabled = lib.RecordsDiagnostics()
				}
				records[sig.Library] = enabled
			}
			if !enabled {
				continue
			}
		}
		events = append(events, db.LibraryEvent{
			Library: sig.Library,
			TS:      time.Now().Unix(),
			Level:   eventLevel(sig),
			Event:   sig.Event,
			FileID:  sig.FileID,
			Path:    sig.Path,
			Detail:  db.TrimDetail(detailOf(sig)),
		})
	}
	if len(events) == 0 {
		return
	}
	if err := s.store.AppendEvents(ctx, events); err != nil {
		// Logged, not retried: the Signals are already in the log tier, and a
		// retry loop against a database that is refusing writes is how a
		// failure becomes an outage.
		slog.Error("recording events", "count", len(events), "err", err)
	}
}

// eventLevel maps a Signal onto the two levels library_events stores.
func eventLevel(sig telemetry.Signal) string {
	if sig.Level == slog.LevelWarn {
		return db.LevelWarn
	}
	return db.LevelError
}

// detailOf is what the user reads in the diagnostics list, so it prefers the
// underlying tool's own message and falls back to the Signal's own words.
func detailOf(sig telemetry.Signal) string {
	switch {
	case sig.Err != nil && sig.Detail != "":
		return sig.Detail + ": " + sig.Err.Error()
	case sig.Err != nil:
		return sig.Err.Error()
	default:
		return sig.Detail
	}
}

// Close drains the queue and writes what is left.
func (s *eventSink) Close() error {
	close(s.ch)
	<-s.done
	if n := s.dropped.Load(); n > 0 {
		slog.Warn("events dropped: the recorder could not keep up", "count", n)
	}
	return nil
}

// globalEventRetention is the retention applied to server-wide events, which
// have no library row to configure them. It mirrors the library defaults so
// there is one policy to reason about rather than two.
func globalEventRetention() (maxEntries int, olderThan int64) {
	return config.DefaultLogMaxEntries,
		time.Now().AddDate(0, 0, -config.DefaultLogMaxAgeDays).Unix()
}
