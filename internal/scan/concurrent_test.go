package scan

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"modernc.org/sqlite"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// TestConcurrentScans runs several libraries' walks at once on one store,
// beside readers standing in for the dashboard's polling, as the laptop
// server did when five scans were started together on a fresh database and
// two failed with SQLITE_BUSY (TC-0184). The server now queues scans, but
// the store must not depend on that: every other writer (uploads, edits,
// conversions, the event sink) still runs beside a scan.
func TestConcurrentScans(t *testing.T) {
	sizes := []int{0, 0, 2, 8, 503}
	for round := 0; round < 3; round++ {
		s := mtest.Store(t)
		ctx := context.Background()

		journal, err := s.JournalMode(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if journal != "wal" {
			t.Fatalf("journal_mode = %q, want wal", journal)
		}

		libs := make([]config.Library, len(sizes))
		for i, n := range sizes {
			libs[i] = config.Library{
				ID: fmt.Sprintf("lib%d", i), Name: fmt.Sprintf("Lib %d", i),
				Path: t.TempDir(), Type: config.MediaTypeVideo,
			}
			if err := s.CreateLibrary(ctx, &libs[i]); err != nil {
				t.Fatal(err)
			}
			for j := 0; j < n; j++ {
				addFile(t, libs[i].Path, fmt.Sprintf("d%d/f%04d.mp4", j%7, j), "x")
			}
		}

		stop := make(chan struct{})
		var readers sync.WaitGroup
		for r := 0; r < 4; r++ {
			readers.Add(1)
			go func() {
				defer readers.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					_, _ = s.CountFiles(ctx, "", nil)
					_, _ = s.ExistingStats(ctx, "lib4", []string{"d0/f0000.mp4", "d1/f0001.mp4"})
				}
			}()
		}

		errs := make([]error, len(libs))
		var scans sync.WaitGroup
		for i := range libs {
			scans.Add(1)
			go func(i int) {
				defer scans.Done()
				// Twice: the second pass updates rows that exist, the way
				// a rescan does, rather than only inserting.
				for pass := 0; pass < 2 && errs[i] == nil; pass++ {
					_, errs[i] = Scan(ctx, s, libs[i])
				}
			}(i)
		}
		scans.Wait()
		close(stop)
		readers.Wait()

		for i, err := range errs {
			if err == nil {
				continue
			}
			var se *sqlite.Error
			code := -1
			if errors.As(err, &se) {
				code = se.Code()
			}
			t.Errorf("round %d: scan of %d files: %v (sqlite code %d)", round, sizes[i], err, code)
		}
		if got, want := fileCount(t, s), 513; got != want {
			t.Errorf("round %d: %d files indexed, want %d", round, got, want)
		}
	}
}
