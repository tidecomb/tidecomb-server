package ffmpegcompat

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"sync"
	"testing"
)

// The report is one JSON object per line, sorted by key, so two runs diff
// cleanly. record() is safe to call from parallel subtests.
var (
	reportMu sync.Mutex
	reportKV = map[string]map[string]any{}
)

// record stores the outcome of one case under key. Fields that depend on the
// run (timings, temp paths) do not belong here: they would show as noise in a
// comparison.
func record(key string, fields map[string]any) {
	reportMu.Lock()
	defer reportMu.Unlock()
	fields["key"] = key
	reportKV[key] = fields
}

func TestMain(m *testing.M) {
	code := m.Run()
	if path := os.Getenv("COMPAT_REPORT"); path != "" {
		if err := writeReport(path); err != nil {
			fmt.Fprintln(os.Stderr, "ffmpegcompat: writing report:", err)
			code = 1
		}
	}
	os.Exit(code)
}

func writeReport(path string) error {
	reportMu.Lock()
	defer reportMu.Unlock()
	keys := make([]string, 0, len(reportKV))
	for k := range reportKV {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, k := range keys {
		if err := enc.Encode(reportKV[k]); err != nil {
			return err
		}
	}
	return nil
}
