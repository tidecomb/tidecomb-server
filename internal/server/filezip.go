package server

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/search"
)

// defaultZipMax caps the total size of the files in one download. There is no
// cap on kinds: what makes a download unworkable is its size (no resume, and
// unzipping needs the space twice over).
const defaultZipMax = 2 << 30

// zipMember is one file that will go into a ZIP.
type zipMember struct {
	abs  string
	rel  string // the file's path in its library, for its entry name
	name string // entry name inside the archive
	lib  string
	kind string
	size int64
}

// zipPlan is what a download would contain right now. The preflight and the
// download both build it, so they cannot disagree about the rules.
type zipPlan struct {
	members []zipMember
	skipped []string // file names of selected files that cannot be read
	total   int64
}

// planZip resolves the form field "selector" (the same JSON the bulk actions
// take: ids, or a search query for everything it matches) through
// filesForSelector, so a caller can only ever download what they can read, and
// sizes the files from disk rather than the index, so the cap holds for the
// bytes that will actually be sent. ok is false once an error has been written.
func (s *Server) planZip(w http.ResponseWriter, r *http.Request) (plan zipPlan, ok bool) {
	var sel selector
	if err := json.Unmarshal([]byte(r.PostFormValue("selector")), &sel); err != nil {
		jsonError(w, http.StatusBadRequest, "selector is not valid JSON")
		return plan, false
	}
	files, capped, code, msg := s.filesForSelector(r.Context(), caller(r), sel)
	if code != 0 {
		jsonError(w, code, msg)
		return plan, false
	}
	if capped {
		jsonError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("a download is limited to %d files; select fewer", maxBatch))
		return plan, false
	}
	if len(sel.Ids) > 0 { // the order the caller named them in
		pos := make(map[string]int, len(sel.Ids))
		for i, id := range sel.Ids {
			if _, dup := pos[id]; !dup {
				pos[id] = i
			}
		}
		slices.SortStableFunc(files, func(a, b db.File) int { return pos[a.ID] - pos[b.ID] })
	}
	for _, f := range files {
		abs, err := s.absPath(r.Context(), &search.Result{Library: f.Library, Path: f.Path})
		var info os.FileInfo
		if err == nil {
			info, err = os.Stat(abs)
		}
		if err != nil || !info.Mode().IsRegular() {
			plan.skipped = append(plan.skipped, path.Base(f.Path))
			continue
		}
		plan.members = append(plan.members, zipMember{
			abs: abs, rel: f.Path, lib: f.Library, kind: f.Type, size: info.Size(),
		})
		plan.total += info.Size()
	}
	nameZipMembers(plan.members)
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

// nameZipMembers gives every member its entry name in one flat folder. Names
// that collide (ignoring case, as macOS and Windows do) get " (2)".
func nameZipMembers(members []zipMember) {
	used := make(map[string]bool, len(members))
	for i := range members {
		name := zipSafeName(path.Base(members[i].rel))
		ext := path.Ext(name)
		stem := strings.TrimSuffix(name, ext)
		for n := 2; used[strings.ToLower(name)]; n++ {
			name = fmt.Sprintf("%s (%d)%s", stem, n, ext)
		}
		used[strings.ToLower(name)] = true
		members[i].name = name
	}
}

// zipSummary is the preflight's answer.
type zipSummary struct {
	Files     int      `json:"files"`
	TotalSize int64    `json:"total_size"`
	MaxSize   int64    `json:"max_size"`
	TooLarge  bool     `json:"too_large"`
	Skipped   []string `json:"skipped"`
}

// handleDownloadSummary says what a download would hold, so a
// client can show it, and refuse, before the browser starts saving anything.
func (s *Server) handleDownloadSummary(w http.ResponseWriter, r *http.Request) {
	plan, ok := s.planZip(w, r)
	if !ok {
		return
	}
	skipped := plan.skipped
	if skipped == nil {
		skipped = []string{}
	}
	writeJSON(w, zipSummary{
		Files:     len(plan.members),
		TotalSize: plan.total,
		MaxSize:   s.zipMax,
		TooLarge:  plan.total > s.zipMax,
		Skipped:   skipped,
	})
}

// handleDownload streams the selected files as one ZIP. The
// archive is written straight into the response and stored uncompressed
// (media already is), so nothing is created on the server: a restart or a
// dropped connection leaves no file behind to clean up.
//
// Once the first byte is out there is no way to report an error, so a file
// that fails partway aborts the connection. The browser then shows a failed
// download, never a well-formed ZIP that is quietly missing something.
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	plan, ok := s.planZip(w, r)
	if !ok {
		return
	}
	if len(plan.members) == 0 {
		jsonError(w, http.StatusConflict, "there are no files available to download")
		return
	}
	if plan.total > s.zipMax {
		jsonError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("this selection is %d bytes; downloads are limited to %d", plan.total, s.zipMax))
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", attachment("files.zip"))
	w.Header().Set("Cache-Control", "no-store")
	zw := zip.NewWriter(w)
	for _, m := range plan.members {
		n, err := addZipMember(zw, m)
		s.metrics.MediaBytesSent(m.lib, m.kind, n)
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
