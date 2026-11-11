package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/staging"
)

// uploadSessionTTL is how long an idle session survives before
// upload_sweep reclaims it. Generous on purpose: a phone backing up over
// a metered connection may pause overnight, and the cost of waiting is
// staged bytes, while the cost of being wrong is a lost backup.
const uploadSessionTTL = 24 * time.Hour

// uploadCreateReq opens a session.
//
// Note what is NOT here: no capture date, no camera, no album, no
// keywords. **Metadata lives in the files.** A record field that did not
// come out of the file is destroyed by the next `tidecomb scan --refresh-all`,
// is invisible to every other tool, and breaks the product's central
// claim. A session declares facts about bytes and nothing else.
type uploadCreateReq struct {
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
	Csig     string `json:"csig,omitempty"`
	// DestDir is an optional library-relative destination directory. It is
	// not metadata — it is the caller's answer to "where does this go",
	// which the library's placement policy would otherwise decide.
	//
	// It exists because clients know different amounts about the
	// destination. The dashboard has a folder tree in front of the user and
	// can name one; a camera-roll backup or a share-sheet extension cannot
	// sensibly ask per file, and leaves this empty so the library decides.
	DestDir string `json:"dest_dir,omitempty"`
}

// handleUploadCreate opens an upload session against a library.
func (s *Server) handleUploadCreate(w http.ResponseWriter, r *http.Request) {
	libID := r.PathValue("id")
	lib, status := s.libUploadable(r.Context(), caller(r), libID)
	if status != 0 {
		jsonError(w, status, uploadGateMessage(status))
		return
	}

	var req uploadCreateReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Size <= 0 {
		jsonError(w, http.StatusBadRequest, "size must be a positive byte count")
		return
	}
	// The extension is the only part of the client's filename that reaches
	// the filesystem, and it is required: scan.KindForExt decides which
	// extractor runs from it, and the CR2 lesson (a CR2 *is* a TIFF, so
	// content sniffing picks the wrong loader) is why guessing is worse
	// than refusing.
	ext := staging.SafeExt(req.Filename)
	if ext == "" {
		jsonError(w, http.StatusBadRequest, "filename must end in a usable extension, e.g. .heic or .mp4")
		return
	}
	// An allow-list, not a sanitizer, and applied here rather than at
	// commit: refusing a 4 GB upload after it has been sent is the
	// difference between a good and a bad client. SafeExt only proves the
	// extension is path-safe; this proves it is a kind this library indexes,
	// so a file that could never be extracted or shown is never staged.
	kind, known := scan.KindForExt(req.Filename)
	if !known || !kindAllowed(kind, lib.Type) {
		jsonError(w, http.StatusBadRequest,
			fmt.Sprintf("%s files cannot be uploaded to a %s library", ext, lib.Type))
		return
	}
	destDir, err := config.CleanRelDir("dest_dir", req.DestDir)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := staging.Ensure(lib.Path); err != nil {
		s.internalError(w, err)
		return
	}

	session := db.UploadSession{
		ID:        db.NewID(),
		Library:   libID,
		UserID:    caller(r).userID,
		Filename:  req.Filename,
		Ext:       ext,
		Size:      req.Size,
		Csig:      req.Csig,
		DestDir:   destDir,
		ExpiresAt: time.Now().Add(uploadSessionTTL).Unix(),
	}
	if err := s.store.CreateUploadSession(r.Context(), session); err != nil {
		s.internalError(w, err)
		return
	}
	w.Header().Set("Upload-Offset", "0")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(session)
}

// handleUploadStatus is the resume probe: how many bytes does the server
// actually have?
func (s *Server) handleUploadStatus(w http.ResponseWriter, r *http.Request) {
	session, ok := s.uploadSession(w, r)
	if !ok {
		return
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(session.Received, 10))
	writeJSON(w, session)
}

// handleUploadAppend appends one chunk.
//
// The client states where it believes it is with Content-Range, and a
// disagreement is a 409 carrying the true offset rather than a silent
// seek — a client guessing at the offset is how a file ends up with a
// hole in the middle that every header-level check reports as healthy.
func (s *Server) handleUploadAppend(w http.ResponseWriter, r *http.Request) {
	session, ok := s.uploadSession(w, r)
	if !ok {
		return
	}
	lib, status := s.libUploadable(r.Context(), caller(r), session.Library)
	if status != 0 {
		jsonError(w, status, uploadGateMessage(status))
		return
	}

	start, end, total, err := parseContentRange(r.Header.Get("Content-Range"))
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if total != session.Size {
		jsonError(w, http.StatusConflict,
			fmt.Sprintf("declared total %d does not match the session's %d", total, session.Size))
		return
	}
	if start != session.Received {
		// The honest answer to "you are not where you think you are" is
		// where the server actually is, so the client resyncs instead of
		// guessing.
		w.Header().Set("Upload-Offset", strconv.FormatInt(session.Received, 10))
		jsonError(w, http.StatusConflict,
			fmt.Sprintf("expected the next chunk at offset %d", session.Received))
		return
	}
	expected := end - start + 1
	if start+expected > session.Size {
		jsonError(w, http.StatusBadRequest, "chunk runs past the declared size")
		return
	}

	path := staging.Path(lib.Path, session.ID, session.Ext)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		f.Close()
		s.internalError(w, err)
		return
	}
	written, copyErr := io.Copy(f, io.LimitReader(r.Body, expected))
	// Trim anything a torn earlier attempt left past this chunk, so the
	// staged file and the session's byte count cannot disagree.
	if truncErr := f.Truncate(start + written); truncErr != nil && copyErr == nil {
		copyErr = truncErr
	}
	// fsync before recording the offset. The row is a promise that these
	// bytes are on disk; making that promise ahead of the data is how a
	// crash produces a session that resumes past a hole.
	if syncErr := f.Sync(); syncErr != nil && copyErr == nil {
		copyErr = syncErr
	}
	f.Close()

	if written > 0 {
		if err := s.store.AdvanceUploadSession(r.Context(), session.ID, start, start+written,
			time.Now().Add(uploadSessionTTL).Unix()); err != nil {
			s.internalError(w, err)
			return
		}
		// Counted here rather than at commit, so a 4 GB video that takes an
		// hour shows movement while it is happening. It is also the honest
		// place: these bytes crossed the wire and were written to disk
		// whether or not the session is ever committed.
		kind, _ := scan.KindForExt(session.Ext)
		s.metrics.MediaBytesReceived(session.Library, string(kind), written)
	}
	if copyErr != nil {
		// Whatever landed is recorded, so the client can resume from the
		// offset rather than starting over.
		w.Header().Set("Upload-Offset", strconv.FormatInt(start+written, 10))
		jsonError(w, http.StatusBadRequest, "the chunk was not fully received")
		return
	}

	w.Header().Set("Upload-Offset", strconv.FormatInt(start+written, 10))
	w.WriteHeader(http.StatusNoContent)
}

// handleUploadAbandon drops a session and its staged bytes.
func (s *Server) handleUploadAbandon(w http.ResponseWriter, r *http.Request) {
	session, ok := s.uploadSession(w, r)
	if !ok {
		return
	}
	// Best effort on the bytes: the library may be offline, and the row
	// must still go or it would resume against a file that is not there.
	if lib, err := s.library(r.Context(), session.Library); err == nil {
		_ = staging.Remove(lib.Path, session.ID, session.Ext)
	}
	if err := s.store.DeleteUploadSession(r.Context(), session.ID); err != nil {
		s.internalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// uploadSession loads the session named by the request and checks the
// caller may write to its library. Writes the error response itself.
func (s *Server) uploadSession(w http.ResponseWriter, r *http.Request) (db.UploadSession, bool) {
	session, err := s.store.UploadSession(r.Context(), r.PathValue("uid"))
	if err != nil {
		if errors.Is(err, db.ErrNoUploadSession) {
			jsonError(w, http.StatusNotFound, "no such upload session")
			return db.UploadSession{}, false
		}
		s.internalError(w, err)
		return db.UploadSession{}, false
	}
	// Checked against the session's library, not a path parameter: the
	// session id is the only thing the client presents, so authorization
	// has to follow it rather than the URL.
	if !caller(r).canWrite(session.Library) {
		jsonError(w, http.StatusForbidden, "no write access to that library")
		return db.UploadSession{}, false
	}
	return session, true
}

// libUploadable mirrors libDeletable: uploading needs write access and a
// live, writable mount. An offline library cannot receive bytes at all,
// and staging them elsewhere would break the atomic-rename commit.
func (s *Server) libUploadable(ctx context.Context, id identity, libID string) (*config.Library, int) {
	lib, err := s.library(ctx, libID)
	if err != nil {
		return nil, http.StatusNotFound
	}
	if !id.canWrite(libID) {
		return nil, http.StatusForbidden
	}
	if err := config.CheckPathExists(lib.Path); err != nil {
		return nil, http.StatusConflict
	}
	if !pathWritable(lib.Path) {
		return nil, http.StatusConflict
	}
	return lib, 0
}

func uploadGateMessage(status int) string {
	switch status {
	case http.StatusNotFound:
		return "no such library"
	case http.StatusForbidden:
		return "no write access to that library"
	default:
		return "library is offline or read-only"
	}
}

// parseContentRange reads "bytes START-END/TOTAL".
//
// Pure, and strict. The unsized forms the header permits ("bytes 0-9/*",
// "bytes */100") are refused: a resumable upload whose total is unknown
// cannot be checked for completeness, and this API requires the total to
// be declared when the session opens.
func parseContentRange(header string) (start, end, total int64, err error) {
	const bad = "Content-Range must look like: bytes 0-1048575/41943040"
	value, ok := strings.CutPrefix(strings.TrimSpace(header), "bytes ")
	if !ok {
		return 0, 0, 0, errors.New(bad)
	}
	span, totalText, ok := strings.Cut(value, "/")
	if !ok {
		return 0, 0, 0, errors.New(bad)
	}
	startText, endText, ok := strings.Cut(span, "-")
	if !ok {
		return 0, 0, 0, errors.New(bad)
	}
	if start, err = strconv.ParseInt(startText, 10, 64); err != nil {
		return 0, 0, 0, errors.New(bad)
	}
	if end, err = strconv.ParseInt(endText, 10, 64); err != nil {
		return 0, 0, 0, errors.New(bad)
	}
	if total, err = strconv.ParseInt(totalText, 10, 64); err != nil {
		return 0, 0, 0, errors.New(bad)
	}
	if start < 0 || end < start || total <= 0 || end >= total {
		return 0, 0, 0, errors.New(bad)
	}
	return start, end, total, nil
}

// kindAllowed reports whether a file of this kind belongs in a library of
// this type. config.KindsFor is the bridge between the two — a mixed
// library holds all three, and a typed one holds exactly its own.
func kindAllowed(kind, libType config.MediaType) bool {
	for _, k := range config.KindsFor(libType) {
		if k == kind {
			return true
		}
	}
	return false
}
