package cutover

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func write(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, _ := os.ReadFile(p)
		rel, _ := filepath.Rel(root, p)
		out[rel] = string(b)
		return nil
	})
	return out
}

func TestMigrateDirRenames(t *testing.T) {
	lib := t.TempDir()
	write(t, filepath.Join(lib, ".old", "clips", "a.mp4"), "A")
	moved, err := MigrateDir(lib, ".old", ".new")
	if err != nil || !moved {
		t.Fatalf("moved=%v err=%v", moved, err)
	}
	if got := tree(t, filepath.Join(lib, ".new")); got["clips/a.mp4"] != "A" || len(got) != 1 {
		t.Fatalf("new tree: %v", got)
	}
	if _, err := os.Stat(filepath.Join(lib, ".old")); !os.IsNotExist(err) {
		t.Fatalf("old folder still there: %v", err)
	}
	// Again: nothing left to move, and that is not an error.
	if moved, err := MigrateDir(lib, ".old", ".new"); moved || err != nil {
		t.Fatalf("second run: moved=%v err=%v", moved, err)
	}
}

func TestMigrateDirMergesWithoutOverwriting(t *testing.T) {
	lib := t.TempDir()
	write(t, filepath.Join(lib, ".old", "clips", "a.mp4"), "old A")
	write(t, filepath.Join(lib, ".old", "clips", "b.mp4"), "old B")
	write(t, filepath.Join(lib, ".old", "x", "y", "c.jpg"), "old C")
	write(t, filepath.Join(lib, ".new", "clips", "a.mp4"), "new A")
	write(t, filepath.Join(lib, ".new", "clips", "a (migrated).mp4"), "taken")

	moved, err := MigrateDir(lib, ".old", ".new")
	if err != nil || !moved {
		t.Fatalf("moved=%v err=%v", moved, err)
	}
	got := tree(t, filepath.Join(lib, ".new"))
	want := map[string]string{
		"clips/a.mp4":              "new A",
		"clips/a (migrated).mp4":   "taken",
		"clips/a (migrated 2).mp4": "old A",
		"clips/b.mp4":              "old B",
		"x/y/c.jpg":                "old C",
	}
	if len(got) != len(want) {
		keys := make([]string, 0, len(got))
		for k := range got {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("merged tree has %v", keys)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if _, err := os.Stat(filepath.Join(lib, ".old")); !os.IsNotExist(err) {
		t.Fatalf("emptied old folder not removed: %v", err)
	}
}

func TestMigrateDirRefusesAFile(t *testing.T) {
	lib := t.TempDir()
	write(t, filepath.Join(lib, ".old"), "not a folder")
	if _, err := MigrateDir(lib, ".old", ".new"); err == nil {
		t.Fatal("a file where the old folder should be was accepted")
	}
	if b, _ := os.ReadFile(filepath.Join(lib, ".old")); string(b) != "not a folder" {
		t.Fatal("the file was touched")
	}
}
