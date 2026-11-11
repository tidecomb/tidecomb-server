package fsmove

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// TestReserveDisambiguates is the anti-clobber guarantee: a name already
// taken never resolves to the same path twice.
func TestReserveDisambiguates(t *testing.T) {
	root := t.TempDir()
	cases := []struct {
		name string
		rel  string
		want []string
	}{
		{"extension", "clips/2024/beach.mp4", []string{
			"clips/2024/beach.mp4", "clips/2024/beach (2).mp4", "clips/2024/beach (3).mp4"}},
		{"no extension", "README", []string{"README", "README (2)"}},
		{"multiple dots", "a.b.mp4", []string{"a.b.mp4", "a.b (2).mp4"}},
		// filepath.Ext returns the whole name here, so a naive stem/ext
		// split disambiguates to " (2).hidden".
		{"dotfile name", "notes/.hidden", []string{"notes/.hidden", "notes/.hidden (2)"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for i, want := range c.want {
				got, err := Reserve(root, c.rel)
				if err != nil {
					t.Fatalf("reserve %d: %v", i, err)
				}
				if rel, _ := filepath.Rel(root, got); filepath.ToSlash(rel) != want {
					t.Errorf("reserve %d = %q, want %q", i, filepath.ToSlash(rel), want)
				}
				if _, err := os.Stat(got); err != nil {
					t.Errorf("reserve %d did not create a placeholder: %v", i, err)
				}
			}
		})
	}
}

// TestReserveIsRaceFree is why Reserve uses O_EXCL rather than a stat probe:
// concurrent callers must never be handed the same name.
func TestReserveIsRaceFree(t *testing.T) {
	root := t.TempDir()
	const n = 16

	var wg sync.WaitGroup
	got := make([]string, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = Reserve(root, "clips/beach.mp4")
		}()
	}
	wg.Wait()

	seen := map[string]bool{}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("reserve %d: %v", i, errs[i])
		}
		if seen[got[i]] {
			t.Fatalf("two callers were handed %q", got[i])
		}
		seen[got[i]] = true
	}
	entries, err := os.ReadDir(filepath.Join(root, "clips"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != n {
		t.Errorf("reserved %d names but %d files exist", n, len(entries))
	}
}
