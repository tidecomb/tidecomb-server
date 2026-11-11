package server

import (
	"context"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

func rollupFixture(t *testing.T) (*Server, *db.Store) {
	t.Helper()
	store := mtest.Store(t)
	ctx := context.Background()
	for _, lib := range []config.Library{
		{ID: "clips", Name: "Clips", Path: t.TempDir(), Type: config.MediaTypeVideo},
		{ID: "quiet", Name: "Quiet", Path: t.TempDir(), Type: config.MediaTypeVideo,
			UsageStats: config.UsageStatsOff},
	} {
		if err := store.CreateLibrary(ctx, &lib); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.UpdateLibraryStats(ctx, db.Library{ID: "clips", FileCount: 12, TotalSize: 999}); err != nil {
		t.Fatal(err)
	}
	srv, _ := newServer(Options{Store: store, ThumbDir: t.TempDir()})
	return srv, store
}

// TestRollupAccumulatesAndSamples covers the distinction the table is built
// on: deltas add across flushes, levels are replaced by the latest.
func TestRollupAccumulatesAndSamples(t *testing.T) {
	srv, store := rollupFixture(t)
	ctx := context.Background()
	now := time.Now()

	srv.metrics.MediaBytesSent("clips", "video", 1000)
	srv.metrics.MediaBytesSent("clips", "video", 500)
	srv.flushRollup(ctx, now)
	// A second window on the same day.
	srv.metrics.MediaBytesSent("clips", "video", 250)
	srv.flushRollup(ctx, now)

	rows, err := store.DailyActivity(ctx, "clips", db.Day(now))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want one per day", len(rows))
	}
	if rows[0].BytesSent != 1750 {
		t.Errorf("bytes_sent = %d, want the day's total 1750", rows[0].BytesSent)
	}
	// Levels are the library's state, not a sum of anything.
	if rows[0].Files != 12 || rows[0].Bytes != 999 {
		t.Errorf("levels = %d files / %d bytes, want the library's current 12 / 999",
			rows[0].Files, rows[0].Bytes)
	}
}

// TestIdleServerWritesGaugesOncePerDay is the energy property, as amended: an
// idle server writes at most one row per library per day — the gauge sample —
// and nothing on subsequent ticks.
//
// The sample is not optional. Deleting files changes a library's trash without
// touching any counter, so a library nobody streams from would otherwise have
// no row on exactly the day its trash grew, which is the question the table
// was added to answer.
func TestIdleServerWritesGaugesOncePerDay(t *testing.T) {
	srv, store := rollupFixture(t)
	ctx := context.Background()
	now := time.Now()

	srv.flushRollup(ctx, now) // takes today's gauge sample
	rows, err := store.DailyActivity(ctx, "clips", db.Day(now))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("first idle flush wrote %d rows, want one gauge sample", len(rows))
	}
	if rows[0].Files != 12 || rows[0].BytesSent != 0 {
		t.Errorf("row = %+v, want the library's gauges and no counter activity", rows[0])
	}

	// Every later tick that day writes nothing at all: no drain, no sample.
	before := rows[0]
	srv.flushRollup(ctx, now)
	srv.flushRollup(ctx, now)
	rows, err = store.DailyActivity(ctx, "clips", db.Day(now))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0] != before {
		t.Errorf("later idle flushes changed the day: %+v", rows)
	}

	// A library with usage statistics off gets no sample either.
	if quiet, _ := store.DailyActivity(ctx, "quiet", db.Day(now)); len(quiet) != 0 {
		t.Errorf("a library with usage stats off recorded %d rows", len(quiet))
	}
}

// TestGaugeSampleFollowsTheDay: the sample is per day, so a new day takes a
// fresh one.
func TestGaugeSampleFollowsTheDay(t *testing.T) {
	srv, store := rollupFixture(t)
	ctx := context.Background()
	now := time.Now()

	srv.flushRollup(ctx, now)
	srv.flushRollup(ctx, now.AddDate(0, 0, 1))

	rows, err := store.DailyActivity(ctx, "clips", db.Day(now))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Errorf("got %d days, want one sample per day", len(rows))
	}
}

// TestRollupHonoursUsageStatsOff: off means no history, the same as it does
// for diagnostics.
func TestRollupHonoursUsageStatsOff(t *testing.T) {
	srv, store := rollupFixture(t)
	ctx := context.Background()
	now := time.Now()

	srv.metrics.MediaBytesSent("clips", "video", 100)
	srv.metrics.MediaBytesSent("quiet", "video", 100)
	srv.flushRollup(ctx, now)

	if rows, _ := store.DailyActivity(ctx, "clips", db.Day(now)); len(rows) != 1 {
		t.Errorf("clips recorded %d rows, want 1", len(rows))
	}
	if rows, _ := store.DailyActivity(ctx, "quiet", db.Day(now)); len(rows) != 0 {
		t.Errorf("a library with usage stats off recorded %d rows, want 0", len(rows))
	}
}

// TestRollupRetention keeps the table from being the one thing nothing trims.
func TestRollupRetention(t *testing.T) {
	srv, store := rollupFixture(t)
	ctx := context.Background()
	now := time.Now()

	old := db.Day(now.AddDate(0, 0, -(usageRetentionDays + 10)))
	if err := store.RecordDaily(ctx, []db.DailyRow{
		{Library: "clips", Day: old, BytesSent: 5},
		{Library: "clips", Day: db.Day(now), BytesSent: 7},
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.pruneRollup(ctx, now); err != nil {
		t.Fatal(err)
	}
	rows, err := store.DailyActivity(ctx, "clips", "0000-00-00")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Day != db.Day(now) {
		t.Errorf("retention kept %+v, want only today's row", rows)
	}
}

// TestDeletingALibraryPurgesItsHistory: the fourth thing DeleteLibrary has to
// purge by hand, there being no FK on purpose.
func TestDeletingALibraryPurgesItsHistory(t *testing.T) {
	srv, store := rollupFixture(t)
	ctx := context.Background()
	now := time.Now()

	srv.metrics.MediaBytesSent("clips", "video", 42)
	srv.flushRollup(ctx, now)
	if rows, _ := store.DailyActivity(ctx, "clips", db.Day(now)); len(rows) == 0 {
		t.Fatal("fixture did not record")
	}
	if err := store.DeleteLibrary(ctx, "clips"); err != nil {
		t.Fatal(err)
	}
	rows, err := store.DailyActivity(ctx, "clips", "0000-00-00")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("a deleted library kept %d days of history", len(rows))
	}
}
