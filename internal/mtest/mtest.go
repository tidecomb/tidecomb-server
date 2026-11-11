// Package mtest provides a disposable SQLite store for integration
// tests. Each call opens a fresh temp-file database, so the whole suite
// runs with no external service (unlike the MongoDB store it replaced,
// which skipped without a URI).
package mtest

import (
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// Store opens a store on a throwaway SQLite file in the test's temp dir
// and closes it on cleanup.
func Store(t *testing.T) *db.Store {
	t.Helper()
	s, err := db.Open(filepath.Join(t.TempDir(), "mm-test.db"))
	if err != nil {
		t.Fatalf("opening test store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
