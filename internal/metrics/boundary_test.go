package metrics_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoPrometheusImportOutsideMetrics is what makes the cardinality bound
// provable rather than aspirational.
//
// If any other package could construct a metric, the label values would come
// from wherever that package happens to have a string — a file path, a search
// term, a username — and no amount of documentation would catch it in review.
// Keeping the import in one package means the whole vocabulary is enumerable,
// and it also keeps the exposition library replaceable.
func TestNoPrometheusImportOutsideMetrics(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps=false",
		"-f", "{{.ImportPath}} {{join .Imports \" \"}}",
		"github.com/tidecomb/tidecomb-server/...").Output()
	if err != nil {
		t.Skipf("go list unavailable: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		pkg, imports, ok := strings.Cut(line, " ")
		if !ok || pkg == "github.com/tidecomb/tidecomb-server/internal/metrics" {
			continue
		}
		if strings.Contains(imports, "github.com/prometheus/client_golang") {
			t.Errorf("%s imports client_golang directly — every metric must be "+
				"declared in internal/metrics so its label values stay enumerable", pkg)
		}
	}
}

// TestPackageOwnsItsFiles is a cheap guard on the same rule for test files,
// which `go list`'s Imports does not cover.
func TestPackageOwnsItsFiles(t *testing.T) {
	root := filepath.Join("..", "..")
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		if strings.Contains(path, filepath.Join("internal", "metrics")) {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		if strings.Contains(string(b), "prometheus/client_golang") {
			t.Errorf("%s references client_golang outside internal/metrics", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
