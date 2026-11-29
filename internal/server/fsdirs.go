// The server-side folder picker behind the dashboard's library Path field.
// A browser's own file chooser sees the viewer's machine, not the server's,
// and does not hand a page full paths, so the server lists its own folders.

package server

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	// maxFSDirs bounds one listing. A folder with more subfolders than this
	// is not one anybody picks by scrolling; the path can still be typed.
	maxFSDirs = 1000
	// maxFSListings bounds listings in flight. A read on a dead network
	// mount cannot be interrupted, so a timed-out request leaves its
	// goroutine (and its slot) behind until the kernel gives up; without a
	// bound, retrying would pile them up without limit.
	maxFSListings = 4
	fsListTimeout = 10 * time.Second
)

var fsListSlots = make(chan struct{}, maxFSListings)

var errFSBusy = errors.New("too many folder listings are still waiting")

type fsDir struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// fsListing is one folder and its immediate subfolders. Every path is built
// here so the dashboard never splits or joins one: separators and roots
// differ by the server's OS, which the browser does not know.
type fsListing struct {
	Path      string  `json:"path"`
	Parent    string  `json:"parent,omitempty"` // empty at a filesystem root
	Crumbs    []fsDir `json:"crumbs"`           // root first, Path last
	Roots     []fsDir `json:"roots"`            // shortcuts to likely starting points
	Dirs      []fsDir `json:"dirs"`
	Truncated bool    `json:"truncated,omitempty"`
}

// handleFSDirs lists the folders inside ?path= on the server (empty = the
// server user's home). Admin-only: it names folders anywhere the server
// process can read. It never returns file names.
func (s *Server) handleFSDirs(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path != "" && !filepath.IsAbs(path) {
		jsonError(w, http.StatusBadRequest, "path must be absolute")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), fsListTimeout)
	defer cancel()
	listing, err := listFSDirs(ctx, path)
	switch {
	case err == nil:
		writeJSON(w, listing)
	case errors.Is(err, errFSBusy):
		jsonError(w, http.StatusServiceUnavailable,
			"the server is still waiting on earlier folder listings; a network drive may not be responding")
	case errors.Is(err, context.DeadlineExceeded):
		jsonError(w, http.StatusGatewayTimeout, "the folder did not respond; a network drive may be disconnected")
	case errors.Is(err, context.Canceled):
		// The caller went away; there is nobody to answer.
	case errors.Is(err, fs.ErrPermission):
		msg := "the server is not allowed to read this folder"
		if runtime.GOOS == "darwin" {
			msg += "; on the server's Mac, check System Settings > Privacy & Security"
		}
		jsonError(w, http.StatusForbidden, msg)
	case errors.Is(err, fs.ErrNotExist):
		jsonError(w, http.StatusNotFound, "this folder does not exist on the server")
	case errors.Is(err, errNotDir):
		jsonError(w, http.StatusBadRequest, "path is not a folder")
	default:
		jsonError(w, http.StatusBadRequest, "the server could not read this folder: "+err.Error())
	}
}

var errNotDir = errors.New("not a directory")

// listFSDirs runs every filesystem call off the request goroutine, so a
// mount that hangs costs the caller no longer than ctx.
func listFSDirs(ctx context.Context, path string) (fsListing, error) {
	select {
	case fsListSlots <- struct{}{}:
	default:
		return fsListing{}, errFSBusy
	}
	type result struct {
		listing fsListing
		err     error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-fsListSlots }()
		l, err := readFSDirs(path)
		done <- result{l, err}
	}()
	select {
	case res := <-done:
		return res.listing, res.err
	case <-ctx.Done():
		return fsListing{}, ctx.Err()
	}
}

func readFSDirs(path string) (fsListing, error) {
	if path == "" {
		path = defaultFSDir()
	}
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	if err != nil {
		return fsListing{}, err
	}
	if !info.IsDir() {
		return fsListing{}, errNotDir
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return fsListing{}, err
	}

	dirs := []fsDir{}
	for _, e := range entries {
		// Dot folders are hidden: the scan skips them too, and they include
		// the trash and staging folders, which can never be a library.
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		full := filepath.Join(path, e.Name())
		isDir := e.IsDir()
		// A link to a folder is offered like a folder (media drives are
		// often linked into place). Only links are stat'ed: one call per
		// entry is slow on a network drive.
		if e.Type()&fs.ModeSymlink != 0 {
			target, err := os.Stat(full)
			isDir = err == nil && target.IsDir()
		}
		if isDir {
			dirs = append(dirs, fsDir{Name: e.Name(), Path: full})
		}
	}
	slices.SortFunc(dirs, func(a, b fsDir) int {
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})

	l := fsListing{Path: path, Crumbs: fsCrumbs(path), Roots: fsRoots(), Dirs: dirs}
	if parent := filepath.Dir(path); parent != path {
		l.Parent = parent
	}
	if len(l.Dirs) > maxFSDirs {
		l.Dirs, l.Truncated = l.Dirs[:maxFSDirs], true
	}
	return l, nil
}

// fsCrumbs splits a clean absolute path into its ancestors, root first.
func fsCrumbs(path string) []fsDir {
	var crumbs []fsDir
	for {
		parent := filepath.Dir(path)
		if parent == path {
			crumbs = append(crumbs, fsDir{Name: path, Path: path})
			break
		}
		crumbs = append(crumbs, fsDir{Name: filepath.Base(path), Path: path})
		path = parent
	}
	slices.Reverse(crumbs)
	return crumbs
}

// defaultFSDir is where browsing starts with no path: the server user's
// home, or the filesystem root when there is none to read (a service
// account, a container).
func defaultFSDir() string {
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		if f, err := os.Open(home); err == nil {
			f.Close()
			return home
		}
	}
	return string(filepath.Separator)
}

// fsRoots lists the shortcuts that exist on this server: home, the places
// each OS mounts drives (/media is also the container convention), and the
// filesystem root, or the drive letters on Windows.
func fsRoots() []fsDir {
	var candidates []fsDir
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		candidates = append(candidates, fsDir{Name: "Home", Path: home})
	}
	if runtime.GOOS == "windows" {
		for c := 'C'; c <= 'Z'; c++ {
			drive := string(c) + `:\`
			candidates = append(candidates, fsDir{Name: drive, Path: drive})
		}
	} else {
		for _, p := range []string{"/Volumes", "/media", "/run/media", "/mnt", "/"} {
			candidates = append(candidates, fsDir{Name: p, Path: p})
		}
	}
	roots := []fsDir{}
	for _, c := range candidates {
		if info, err := os.Stat(c.Path); err == nil && info.IsDir() {
			roots = append(roots, c)
		}
	}
	return roots
}
