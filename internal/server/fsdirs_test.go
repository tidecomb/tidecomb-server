package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func fsDirsURL(path string) string {
	return "/api/fs/dirs?path=" + url.QueryEscape(path)
}

func getFSDirs(t *testing.T, h http.Handler, path string) fsListing {
	t.Helper()
	w := adminReq(t, h, "GET", fsDirsURL(path), "")
	if w.Code != http.StatusOK {
		t.Fatalf("list %q: %d %s", path, w.Code, w.Body)
	}
	var l fsListing
	if err := json.Unmarshal(w.Body.Bytes(), &l); err != nil {
		t.Fatal(err)
	}
	return l
}

func fsNames(dirs []fsDir) []string {
	names := []string{}
	for _, d := range dirs {
		names = append(names, d.Name)
	}
	return names
}

func TestFSDirsListsOnlyVisibleFolders(t *testing.T) {
	h, _, _ := testServer(t)
	root := t.TempDir()
	for _, d := range []string{"videos", "Music", "photos/2020", ".tc-trash", ".tc-staging", ".hidden"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "a.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	l := getFSDirs(t, h, root+string(filepath.Separator))
	// Case-insensitive order; no files and no dot folders.
	if got, want := fsNames(l.Dirs), []string{"Music", "photos", "videos"}; !slices.Equal(got, want) {
		t.Errorf("dirs = %q, want %q", got, want)
	}
	if l.Path != root || l.Parent != filepath.Dir(root) || l.Truncated {
		t.Errorf("path %q parent %q truncated %v", l.Path, l.Parent, l.Truncated)
	}
	if l.Dirs[0].Path != filepath.Join(root, "Music") {
		t.Errorf("child path = %q", l.Dirs[0].Path)
	}
	if len(l.Crumbs) < 2 || l.Crumbs[len(l.Crumbs)-1].Path != root ||
		filepath.Dir(l.Crumbs[0].Path) != l.Crumbs[0].Path {
		t.Errorf("crumbs = %+v", l.Crumbs)
	}

	// A folder with no subfolders is an empty array on the wire, not null.
	w := adminReq(t, h, "GET", fsDirsURL(filepath.Join(root, "Music")), "")
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["dirs"]) != "[]" {
		t.Errorf("empty dirs = %s", raw["dirs"])
	}
}

func TestFSDirsLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating links needs privileges on Windows")
	}
	h, _, _ := testServer(t)
	root, target := t.TempDir(), t.TempDir()
	file := filepath.Join(target, "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{
		"to-dir": target, "to-file": file, "broken": filepath.Join(target, "gone"),
	} {
		if err := os.Symlink(to, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	l := getFSDirs(t, h, root)
	if got, want := fsNames(l.Dirs), []string{"to-dir"}; !slices.Equal(got, want) {
		t.Fatalf("dirs = %q, want %q", got, want)
	}
	// The link's own path is what gets picked, not where it points.
	if l.Dirs[0].Path != filepath.Join(root, "to-dir") {
		t.Errorf("link path = %q", l.Dirs[0].Path)
	}
}

func TestFSDirsDefaultsToHome(t *testing.T) {
	h, _, _ := testServer(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	l := getFSDirs(t, h, "")
	if l.Path != home {
		t.Errorf("default path = %q, want %q", l.Path, home)
	}
	if len(l.Roots) == 0 || l.Roots[0] != (fsDir{Name: "Home", Path: home}) {
		t.Errorf("roots = %+v", l.Roots)
	}
}

func TestFSDirsTruncates(t *testing.T) {
	h, _, _ := testServer(t)
	root := t.TempDir()
	for i := range maxFSDirs + 1 {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("d%05d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	l := getFSDirs(t, h, root)
	if len(l.Dirs) != maxFSDirs || !l.Truncated {
		t.Errorf("got %d dirs, truncated %v", len(l.Dirs), l.Truncated)
	}
}

func TestFSDirsErrors(t *testing.T) {
	h, _, _ := testServer(t)
	root := t.TempDir()
	file := filepath.Join(root, "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		want       int
	}{
		{"relative", "some/where", http.StatusBadRequest},
		{"missing", filepath.Join(root, "gone"), http.StatusNotFound},
		{"file", file, http.StatusBadRequest},
	} {
		if w := adminReq(t, h, "GET", fsDirsURL(tc.path), ""); w.Code != tc.want {
			t.Errorf("%s: got %d %s, want %d", tc.name, w.Code, w.Body, tc.want)
		}
	}

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		locked := filepath.Join(root, "locked")
		if err := os.Mkdir(locked, 0); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(locked, 0o755)
		if w := adminReq(t, h, "GET", fsDirsURL(locked), ""); w.Code != http.StatusForbidden {
			t.Errorf("unreadable: got %d %s, want 403", w.Code, w.Body)
		}
	}
}

func TestFSDirsAdminOnly(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"admin"}}`)
	// Even an admin of one library may not look around the server.
	cookie := login(t, h, "viewer1", "passphrase1")
	target := fsDirsURL(t.TempDir())
	if w := jsonReq(t, h, "GET", target, "", cookie); w.Code != http.StatusForbidden {
		t.Errorf("library admin: got %d, want 403", w.Code)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", target, nil))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("anonymous: got %d, want 401", w.Code)
	}
}

// A listing stuck on a dead mount keeps its slot, so retries are refused
// instead of piling up goroutines.
func TestFSDirsBoundsStuckListings(t *testing.T) {
	for range maxFSListings {
		fsListSlots <- struct{}{}
	}
	defer func() {
		for range maxFSListings {
			<-fsListSlots
		}
	}()
	if _, err := listFSDirs(context.Background(), t.TempDir()); !errors.Is(err, errFSBusy) {
		t.Errorf("err = %v, want errFSBusy", err)
	}
}
