package server

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/search"
)

// defaultCollectionZipMax caps the total size of the files in one collection
// download. There is no cap on kinds: what makes a download unworkable is its
// size (no resume, and unzipping needs the space twice over).
const defaultCollectionZipMax = 2 << 30

// zipMember is one file that will go into a collection's ZIP.
type zipMember struct {
	rec  search.Result
	abs  string
	name string // entry name inside the archive
	size int64
}

// zipPlan is what a collection download would contain right now. The preflight
// and the download both build it, so they cannot disagree about the rules.
type zipPlan struct {
	members []zipMember
	skipped []string // file names of members whose file cannot be read
	total   int64
}

// planCollectionZip resolves c's members as /items does (order, and only what
// the caller may read) and sizes them from disk rather than the index, so the
// cap holds for the bytes that will actually be sent. A POST names a selection
// in the form field "ids" (comma-separated): it narrows the members and can
// never add to them. ok is false once an error has been written.
func (s *Server) planCollectionZip(w http.ResponseWriter, r *http.Request, c *db.Collection) (plan zipPlan, ok bool) {
	results, err := s.resolveCollectionMembers(r, c, false, 0)
	if err != nil {
		var qerr *invalidSavedQueryError
		if errors.As(err, &qerr) {
			jsonError(w, http.StatusBadRequest, "this saved search is not valid: "+qerr.Error())
			return plan, false
		}
		s.internalError(w, err)
		return plan, false
	}
	var selected map[string]bool // nil: every member
	if r.Method == http.MethodPost {
		selected = map[string]bool{}
		for _, id := range strings.Split(r.PostFormValue("ids"), ",") {
			if id != "" {
				selected[id] = true
			}
		}
		if len(selected) == 0 {
			jsonError(w, http.StatusBadRequest, "ids names no files")
			return plan, false
		}
	}
	for _, rec := range results {
		if selected != nil && !selected[rec.ID] {
			continue
		}
		abs, err := s.absPath(r.Context(), &rec)
		var info os.FileInfo
		if err == nil {
			info, err = os.Stat(abs)
		}
		if err != nil || !info.Mode().IsRegular() {
			plan.skipped = append(plan.skipped, path.Base(rec.Path))
			continue
		}
		plan.members = append(plan.members, zipMember{rec: rec, abs: abs, size: info.Size()})
		plan.total += info.Size()
	}
	nameZipMembers(plan.members, c.Ordered && !c.IsDynamic())
	return plan, true
}

// zipSafeName makes one path component that extracts on any system: no
// separators or characters Windows refuses, and never "." or "..".
func zipSafeName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || strings.ContainsRune(`\/:*?"<>|`, r) {
			return '_'
		}
		return r
	}, name)
	if strings.Trim(name, ". ") == "" {
		return "file"
	}
	return name
}

// nameZipMembers gives every member its entry name in one flat folder. An
// ordered collection's names are numbered so they sort in its order; names
// that still collide (ignoring case, as macOS and Windows do) get " (2)".
func nameZipMembers(members []zipMember, ordered bool) {
	width := max(3, len(fmt.Sprint(len(members))))
	used := make(map[string]bool, len(members))
	for i := range members {
		name := zipSafeName(path.Base(members[i].rec.Path))
		if ordered {
			name = fmt.Sprintf("%0*d - %s", width, i+1, name)
		}
		ext := path.Ext(name)
		stem := strings.TrimSuffix(name, ext)
		for n := 2; used[strings.ToLower(name)]; n++ {
			name = fmt.Sprintf("%s (%d)%s", stem, n, ext)
		}
		used[strings.ToLower(name)] = true
		members[i].name = name
	}
}

// collectionZipSummary is the preflight's answer.
type collectionZipSummary struct {
	Files     int      `json:"files"`
	TotalSize int64    `json:"total_size"`
	MaxSize   int64    `json:"max_size"`
	TooLarge  bool     `json:"too_large"`
	Skipped   []string `json:"skipped"`
}

// handleCollectionDownloadSummary says what a download would hold, so a
// client can show it, and refuse, before the browser starts saving anything.
func (s *Server) handleCollectionDownloadSummary(w http.ResponseWriter, r *http.Request) {
	c, _ := s.collectionWithRole(w, r, collRoleRank(collRoleViewer))
	if c == nil {
		return
	}
	plan, ok := s.planCollectionZip(w, r, c)
	if !ok {
		return
	}
	skipped := plan.skipped
	if skipped == nil {
		skipped = []string{}
	}
	writeJSON(w, collectionZipSummary{
		Files:     len(plan.members),
		TotalSize: plan.total,
		MaxSize:   s.collectionZipMax,
		TooLarge:  plan.total > s.collectionZipMax,
		Skipped:   skipped,
	})
}

// handleCollectionDownload streams the collection's files as one ZIP. The
// archive is written straight into the response and stored uncompressed
// (media already is), so nothing is created on the server: a restart or a
// dropped connection leaves no file behind to clean up.
//
// Once the first byte is out there is no way to report an error, so a file
// that fails partway aborts the connection. The browser then shows a failed
// download, never a well-formed ZIP that is quietly missing something.
func (s *Server) handleCollectionDownload(w http.ResponseWriter, r *http.Request) {
	c, _ := s.collectionWithRole(w, r, collRoleRank(collRoleViewer))
	if c == nil {
		return
	}
	plan, ok := s.planCollectionZip(w, r, c)
	if !ok {
		return
	}
	if len(plan.members) == 0 {
		jsonError(w, http.StatusConflict, "there are no files available to download")
		return
	}
	if plan.total > s.collectionZipMax {
		jsonError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("this collection is %d bytes; downloads are limited to %d", plan.total, s.collectionZipMax))
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", attachment(zipSafeName(c.Name)+".zip"))
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		return
	}

	zw := zip.NewWriter(w)
	for _, m := range plan.members {
		n, err := addZipMember(zw, m)
		s.metrics.MediaBytesSent(m.rec.Library, m.rec.Type, n)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	if err := zw.Close(); err != nil {
		panic(http.ErrAbortHandler)
	}
}

// addZipMember copies one file into the archive, exactly the size the plan
// counted: a file that has shrunk is an error, and one that has grown is not
// allowed to carry the download past the cap.
func addZipMember(zw *zip.Writer, m zipMember) (int64, error) {
	f, err := os.Open(m.abs)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	out, err := zw.CreateHeader(&zip.FileHeader{Name: m.name, Method: zip.Store, Modified: info.ModTime()})
	if err != nil {
		return 0, err
	}
	return io.CopyN(out, f, m.size)
}
