package fsmove

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Reserve is the single choke point through which organize, the move
// action and the trash all place files. filepath.Join cleans, so a rel
// carrying ".." resolves outside root — and the reservation, and the move
// onto it, would happen there.
func TestReserveRefusesAnEscapingRelativePath(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "..", "escaped.txt")

	for _, rel := range []string{
		"../escaped.txt",
		"a/../../escaped.txt",
		"a/b/../../../escaped.txt",
	} {
		got, err := Reserve(root, rel)
		if !errors.Is(err, ErrEscapesRoot) {
			t.Errorf("Reserve(%q): got (%q, %v), want ErrEscapesRoot", rel, got, err)
		}
	}
	// Nothing may have been created outside the root — Reserve claims a
	// name by creating a placeholder, so a missed check leaves a file.
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatal("Reserve created a placeholder outside its root")
	}
}

func TestReserveAllowsOrdinaryNestedPaths(t *testing.T) {
	root := t.TempDir()
	got, err := Reserve(root, "Album/2024/clip.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if !within(root, got) {
		t.Fatalf("reserved %q, which is not under %q", got, root)
	}
	if _, err := os.Stat(got); err != nil {
		t.Fatalf("placeholder not created: %v", err)
	}
}

// A rel that merely *contains* ".." without escaping is fine, and so is a
// filename with dots in it — the check is about where the path lands, not
// about the characters in it.
func TestReserveAllowsDotsThatDoNotEscape(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"a/b/../c.mp4", "my..movie.mp4", "a/./b.mp4"} {
		if _, err := Reserve(root, rel); err != nil {
			t.Errorf("Reserve(%q): unexpected error %v", rel, err)
		}
	}
}

func TestWithin(t *testing.T) {
	root := "/lib"
	for path, want := range map[string]bool{
		"/lib":          true,
		"/lib/a":        true,
		"/lib/a/b.mp4":  true,
		"/lib2":         false,
		"/lib2/a":       false,
		"/":             false,
		"/etc/passwd":   false,
		"/lib/../etc/x": false,
	} {
		if got := within(root, filepath.Clean(path)); got != want {
			t.Errorf("within(%q, %q) = %v, want %v", root, path, got, want)
		}
	}
}
