// Package similarreport owns the similar-media report: the result of one
// perceptual-similarity run, in tidecomb's own terms, kept on disk
// between the run and the cleanup a user does from it.
//
// It is the boundary that keeps czkawka decoupled. internal/similar is the
// only code that knows czkawka exists; it hands back []similar.Group, and
// Resolve turns that into a Report of record ids. The job, the store, the
// API and the web UI speak only Report, so a different provider later
// produces the same report and nothing downstream changes.
//
// Why a file under $DATA_DIR/similar and not a table: the report is derived
// (re-running reproduces it) and replaced as a whole on each run, and the
// only read is "all of it, filtered to what the caller can see". See
// TC-0156.
package similarreport

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/similar"
)

// Version is the report format this server writes and understands. A file
// carrying a newer version is refused rather than half-read.
const Version = 1

// Params are the tolerances a run was made with, recorded so the page can
// say what "similar" meant for this report. Zero means the provider's own
// default was used.
type Params struct {
	// MaxDifference is the photo tolerance, 0-40.
	MaxDifference int `json:"max_difference,omitempty"`
	// Tolerance is the video frame-difference tolerance, 0-20.
	Tolerance int `json:"tolerance,omitempty"`
}

// Member is one file in a group, as stored. It carries no absolute path:
// the record id is what the read path resolves, and library + rel_path are
// what the file was called when the run found it.
type Member struct {
	ID      string `json:"id"`
	Library string `json:"library"`
	RelPath string `json:"rel_path"`
	// Score is the perceptual distance from the group's first member.
	// Photos only — czkawka's video and music results carry no per-file
	// score — so it is nil for every other kind, and a 0 here means
	// "identical to the first member", never "no score".
	Score *int `json:"score,omitempty"`

	// Found is what the provider reported for this file, for callers that
	// print a run straight away (the CLI). It is never persisted: the
	// report is ids, and the read path takes everything else from the
	// index as it stands at read time.
	Found similar.Entry `json:"-"`
}

// Group is one set of files the run considers similar. It always holds at
// least two members when written.
type Group struct {
	Members []Member `json:"members"`
}

// Report is one run's result for one kind.
type Report struct {
	Version   int       `json:"version"`
	Kind      string    `json:"kind"`
	CreatedAt time.Time `json:"created_at"`
	// CreatedBy is the username of the admin who started the run.
	CreatedBy string `json:"created_by,omitempty"`
	Params    Params `json:"params"`
	// ScanSeconds is how long the similarity helper took, for estimating
	// the cost of a rescan. Absent on reports written before it existed.
	ScanSeconds float64 `json:"scan_seconds,omitempty"`
	// Libraries are the ids of the libraries the run covered.
	Libraries []string `json:"libraries"`
	Groups    []Group  `json:"groups"`
	// Unindexed counts matched files the index did not know, dropped at
	// write time. DroppedGroups counts groups that fell below two members
	// because of it.
	Unindexed     int `json:"unindexed,omitempty"`
	DroppedGroups int `json:"dropped_groups,omitempty"`
}

// FileCount is the number of members across every group.
func (r *Report) FileCount() int {
	n := 0
	for _, g := range r.Groups {
		n += len(g.Members)
	}
	return n
}

// ValidKind reports whether kind names a report. It is also what keeps a
// request parameter from choosing an arbitrary file name.
func ValidKind(kind string) bool {
	switch kind {
	case similar.KindPhoto, similar.KindVideo, similar.KindAudio:
		return true
	}
	return false
}

// Store keeps the last report per kind as $dir/<kind>.json, and caches the
// parsed form keyed by the file's mtime and size, so a page load re-reads
// the file only after a run has replaced it.
//
// A report handed out by Load is shared with every other caller and must
// not be modified.
type Store struct {
	dir string

	mu    sync.Mutex
	cache map[string]cachedReport
}

type cachedReport struct {
	mtime  time.Time
	size   int64
	report *Report
}

// NewStore returns a store rooted at dir, which need not exist yet. An
// empty dir is a store with nothing in it that refuses writes, rather than
// one that writes relative to the working directory.
func NewStore(dir string) *Store {
	return &Store{dir: dir, cache: map[string]cachedReport{}}
}

func (s *Store) path(kind string) string {
	return filepath.Join(s.dir, kind+".json")
}

// Save replaces the report for r.Kind atomically: it is written to a
// temporary file in the same directory and renamed over the old one, so a
// reader sees either the whole previous report or the whole new one.
func (s *Store) Save(r *Report) error {
	if s.dir == "" {
		return errors.New("similar report store has no data directory")
	}
	if !ValidKind(r.Kind) {
		return fmt.Errorf("unknown report kind %q", r.Kind)
	}
	if r.Version == 0 {
		r.Version = Version
	}
	if r.Groups == nil {
		r.Groups = []Group{}
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, "."+r.Kind+"-*.json")
	if err != nil {
		return err
	}
	// Removing after a successful rename is a no-op error, ignored.
	defer os.Remove(tmp.Name())
	if err := json.NewEncoder(tmp).Encode(r); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path(r.Kind))
}

// Load returns the last report for kind, or nil with no error when no run
// has produced one yet.
func (s *Store) Load(kind string) (*Report, error) {
	if !ValidKind(kind) {
		return nil, fmt.Errorf("unknown report kind %q", kind)
	}
	if s.dir == "" {
		return nil, nil
	}
	// Stat the opened descriptor, not the path, so the cache key always
	// describes the bytes actually read even if a run renames a new report
	// into place in between.
	f, err := os.Open(s.path(kind))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	c, ok := s.cache[kind]
	s.mu.Unlock()
	if ok && c.mtime.Equal(st.ModTime()) && c.size == st.Size() {
		return c.report, nil
	}

	var r Report
	if err := json.NewDecoder(f).Decode(&r); err != nil {
		return nil, fmt.Errorf("reading %s report: %w", kind, err)
	}
	if r.Version > Version {
		return nil, fmt.Errorf("%s report is format version %d; this server reads up to %d",
			kind, r.Version, Version)
	}
	if r.Groups == nil {
		r.Groups = []Group{}
	}

	s.mu.Lock()
	s.cache[kind] = cachedReport{mtime: st.ModTime(), size: st.Size(), report: &r}
	s.mu.Unlock()
	return &r, nil
}
