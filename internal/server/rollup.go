package server

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// flushRollup folds what has accumulated since the last flush into the daily
// table.
//
// Called from the maintenance tick and again at shutdown. It adds **no timer**:
// the scheduler already ticks every five minutes whether or not this exists,
// so an idle appliance is never woken to record that nothing happened — and
// when nothing has happened there is nothing to drain, so it writes no rows,
// touches no disk and spins up no drive.
//
// What a SIGKILL costs is therefore bounded by one tick. That is a better
// trade than an hourly job, which would lose more on a kill *and* need a
// wakeup to justify itself.
func (s *Server) flushRollup(ctx context.Context, now time.Time) {
	day := db.Day(now)
	deltas := s.metrics.DrainRollup()

	// Gauges are sampled once a day even when no counter moved.
	//
	// Without this the gauge columns have holes on exactly the days that matter
	// most: deleting files changes a library's trash without touching
	// bytes_sent, writes or events, so a library nobody streams from would
	// record nothing on the day its trash grew — which is the question this
	// table was asked to answer.
	//
	// One row per library per day is a rounding error against the two years
	// kept, and it happens on a tick the scheduler was running anyway, so the
	// "an idle appliance writes nothing" property is preserved in the way that
	// matters: nothing is woken, and nothing is written more than once a day.
	sampleGauges := s.takeGaugeDay(day)
	if len(deltas) == 0 && !sampleGauges {
		return
	}

	// Levels come from the library row rather than from the drain: files,
	// bytes and trash size are facts about the library at this moment, not
	// things that happened during the window.
	stats, err := s.store.LibraryStats(ctx)
	if err != nil {
		slog.Error("rolling up activity: reading library stats", "err", err)
		return
	}
	level := make(map[string]db.Library, len(stats))
	for _, st := range stats {
		level[st.ID] = st
	}

	rows := make([]db.DailyRow, 0, len(deltas))
	for id, d := range deltas {
		// A library with usage statistics switched off is dropped here rather
		// than never counted: the in-memory tally costs nothing and the
		// setting is about what is *kept*. A library that has been deleted is
		// dropped too — its row would be an orphan the delete just purged.
		lib, err := s.library(ctx, id)
		if err != nil || !lib.RecordsUsage() {
			continue
		}
		row := db.DailyRow{
			Library: id, Day: day,
			BytesSent: d.BytesSent, BytesRecv: d.BytesRecv, Uploads: d.Uploads,
			Writes: d.Writes, Events: d.Events,
		}
		if st, ok := level[id]; ok {
			row.Files, row.Bytes, row.TrashBytes = st.FileCount, st.TotalSize, st.TrashBytes
		}
		rows = append(rows, row)
	}
	if sampleGauges {
		// Every usage-recording library gets today's gauges, including the ones
		// with no counter activity. Libraries already in rows are skipped —
		// they carry the same gauges and their counters as well.
		seen := make(map[string]bool, len(rows))
		for _, r := range rows {
			seen[r.Library] = true
		}
		libs, err := s.store.ListLibraries(ctx)
		if err != nil {
			slog.Error("rolling up activity: listing libraries", "err", err)
		}
		for _, lib := range libs {
			if seen[lib.ID] || !lib.RecordsUsage() {
				continue
			}
			row := db.DailyRow{Library: lib.ID, Day: day}
			if st, ok := level[lib.ID]; ok {
				row.Files, row.Bytes, row.TrashBytes = st.FileCount, st.TotalSize, st.TrashBytes
			}
			rows = append(rows, row)
		}
	}

	if err := s.store.RecordDaily(ctx, rows); err != nil {
		// Logged, not retried: the numbers are statistics, and a retry loop
		// against a database that is refusing writes is how a nice-to-have
		// becomes an outage.
		slog.Error("rolling up activity", "days", len(rows), "err", err)
	}
}

// takeGaugeDay reports whether this flush owns today's gauge sample, claiming
// it if so. Concurrent because a shutdown flush can race the scheduler's.
func (s *Server) takeGaugeDay(day string) bool {
	s.gaugeDayMu.Lock()
	defer s.gaugeDayMu.Unlock()
	if s.gaugeDay == day {
		return false
	}
	s.gaugeDay = day
	return true
}

// usageRetentionDays is how long daily rows are kept.
//
// Global rather than per-library, and generous: the table is a few thousand
// rows at this resolution, so the cost of two years of history is nothing and
// the value of comparing this month to last summer is real.
const usageRetentionDays = 730

// pruneRollup applies the retention. Runs with the server-wide log_prune.
func (s *Server) pruneRollup(ctx context.Context, now time.Time) error {
	cutoff := db.Day(now.AddDate(0, 0, -usageRetentionDays))
	_, err := s.store.PruneDailyActivity(ctx, cutoff)
	return err
}

// maxActivityDays bounds a history request. Two years is the retention, so
// this is about the response rather than the table.
const maxActivityDays = usageRetentionDays

// handleLibraryActivity returns a library's daily totals, for the dashboard's
// activity graphs.
//
// Gated on read access to the library rather than on admin: these are the
// owner's own numbers about their own library, and they are the reason the
// usage_stats setting exists. Nothing here is per-file or per-user — the
// deepest this data has ever gone is the library.
func (s *Server) handleLibraryActivity(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	lib, err := s.library(r.Context(), id)
	if err != nil {
		jsonError(w, http.StatusNotFound, "library not found")
		return
	}
	if !caller(r).canRead(id) {
		jsonError(w, http.StatusForbidden, "no access to this library")
		return
	}

	days := 30
	if n, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && n > 0 {
		days = min(n, maxActivityDays)
	}
	rows, err := s.store.DailyActivity(r.Context(), id,
		db.Day(time.Now().AddDate(0, 0, -days)))
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, map[string]any{
		// Reported so a client can explain an empty graph as "switched off"
		// rather than "nothing happened", which are very different answers.
		"recording": lib.RecordsUsage(),
		"days":      rows,
	})
}
