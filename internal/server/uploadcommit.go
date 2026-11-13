package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/fsmove"
	"github.com/tidecomb/tidecomb-server/internal/metrics"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/staging"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// uploadDuplicateResp is the answer when the library already holds these
// exact bytes. It is a 200, not a 409: to a backup client "you already have
// this" is success, and the whole point of a repeat backup is that most of
// it is already there.
type uploadDuplicateResp struct {
	Status string  `json:"status"` // always "duplicate"
	File   db.File `json:"file"`
}

// handleUploadComplete turns a staged upload into a file in the library.
//
// The order of the steps below is the design, not an implementation
// detail. Each check is placed where it is cheap and where failing it is
// still reversible, and the file reaches the visible tree before the record
// reaches the database — the mirror of delete.go's argument that a delete
// must unlink before it purges. A crash between them leaves a file the next
// scan indexes; the reverse order leaves a record pointing at nothing.
func (s *Server) handleUploadComplete(w http.ResponseWriter, r *http.Request) {
	session, ok := s.uploadSession(w, r)
	if !ok {
		return
	}
	lib, status := s.libUploadable(r.Context(), caller(r), session.Library)
	if status != 0 {
		jsonError(w, status, uploadGateMessage(status))
		return
	}
	force := r.URL.Query().Get("force") == "1"
	abs := staging.Path(lib.Path, session.ID, session.Ext)

	// 1. The staged file must be exactly as long as the session promised.
	// The session row is kept on every failure below: the bytes are still
	// on disk and a client that can explain itself may retry.
	st, err := os.Stat(abs)
	if err != nil {
		jsonError(w, http.StatusConflict, "no staged bytes for this upload")
		return
	}
	if st.Size() != session.Size {
		s.metrics.UploadFinished(session.Library, metrics.UploadFailed)
		jsonError(w, http.StatusConflict, fmt.Sprintf(
			"staged %d bytes, session declared %d", st.Size(), session.Size))
		return
	}

	// 2. And they must be the bytes the client said it was sending. This
	// catches a proxy or a client that mangled the body: every earlier
	// check counted bytes, and only this one looks at them.
	csig, err := scan.ContentSignature(abs)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if session.Csig != "" && csig != session.Csig {
		// Worth a record rather than a bare 409. Every other check here
		// counts bytes; this is the one that says the bytes themselves
		// arrived wrong, which means something between the client and the
		// disk is corrupting them — a mangling proxy, a failing link — and
		// that is invisible unless someone writes it down.
		s.report(r.Context(), telemetry.Signal{
			Event: telemetry.EventUploadFailed, Library: session.Library,
			Detail: "uploaded bytes did not match the declared content signature",
			Err:    fmt.Errorf("declared %s, received %s", session.Csig, csig),
		})
		s.metrics.UploadFinished(session.Library, metrics.UploadFailed)
		jsonError(w, http.StatusConflict, "received bytes do not match the declared content signature")
		return
	}

	// 3. Refuse a truncated container here, where it costs one rejected
	// upload. A short MP4 is invisible to every other layer — ffprobe reads
	// the intact headers and reports a duration the file cannot deliver, so
	// it would index, search and half-play, and only a --verify sweep months
	// later would find it.
	if missing, checked := scan.CheckIntegrity(abs); checked && missing > 0 {
		s.report(r.Context(), telemetry.Signal{
			Event: telemetry.EventUploadFailed, Library: session.Library,
			Detail: "refused a truncated upload", Err: fmt.Errorf("%d bytes short", missing),
		})
		s.metrics.UploadFinished(session.Library, metrics.UploadFailed)
		jsonError(w, http.StatusConflict, fmt.Sprintf(
			"the uploaded file is incomplete: %d bytes short of what its container declares", missing))
		return
	}

	// 4. Content dedupe, against the bytes actually received rather than
	// against whatever the client's probe guessed.
	if !force {
		if existing, found, err := s.store.FileByCsigSize(r.Context(), session.Library, csig, st.Size()); err != nil {
			s.internalError(w, err)
			return
		} else if found {
			_ = staging.Remove(lib.Path, session.ID, session.Ext)
			_ = s.store.DeleteUploadSession(r.Context(), session.ID)
			s.metrics.UploadFinished(session.Library, metrics.UploadDuplicate)
			writeJSON(w, uploadDuplicateResp{Status: "duplicate", File: existing})
			return
		}
	}

	// 5. Read the metadata out of the file, because 6 cannot choose a path
	// without it. Normalize stays off: the keys→ilst remux rewrites the
	// file, which is minutes of work for a large video on a goroutine the
	// client is holding a socket open for. The next scan does it.
	stagedRel := staging.LibRel(session.ID, session.Ext)
	doc, err := scan.ExtractInto(r.Context(), *lib, stagedRel, scan.ExtractOptions{
		Normalize: false,
		// Derive path-based metadata from the name the client declared, not
		// from the staging path — otherwise a photo's album is
		// ".tc-staging" and an untagged track's title is a session id.
		// Bare, with no directory: where it will end up is step 6's job,
		// and a template keyed on {album} legitimately cannot place a file
		// whose album is not yet knowable.
		NameRel: uploadBase(session) + session.Ext,
	})
	if err != nil {
		s.report(r.Context(), telemetry.Signal{
			Event: telemetry.EventUploadFailed, Library: session.Library,
			Detail: "metadata extraction failed for an upload", Err: err,
		})
		s.metrics.UploadFinished(session.Library, metrics.UploadFailed)
		jsonError(w, http.StatusUnprocessableEntity, "could not read metadata from the uploaded file")
		return
	}

	// 6. Where it goes. Base and Ext come from the session, not from the
	// document: ExtractInto read a file named after the session id, so the
	// document's own path would place every upload under its id.
	fields := fieldsFromFile(doc)
	fields.Base = uploadBase(session)
	fields.Ext = session.Ext
	rel, viaInbox, err := placeRel(*lib, fields, session.DestDir, true)
	if err != nil {
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	// 7-8 are the only part a scan or a convert may not run beside.
	release, ok := s.ingest.commit(r.Context(), session.Library, ingestCommitWait)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(ingestCommitWait.Seconds())))
		jsonError(w, http.StatusConflict, "a scan or conversion is running in this library — the upload is staged, retry the commit")
		return
	}
	defer release()

	// 7. Reserve claims the name with O_EXCL, so two commits of files both
	// called IMG_0001.HEIC cannot clobber each other. Ingest always
	// suffixes and never fails: two phones legitimately hold the same
	// filename, and byte-identical duplicates never get here because dedupe
	// is step 4 — so a collision here is a real clash between real files.
	placed, err := fsmove.MoveReserved(abs, lib.Path, rel)
	if err != nil {
		s.report(r.Context(), telemetry.Signal{
			Event: telemetry.EventUploadFailed, Library: session.Library,
			Path: rel, Detail: "could not place an uploaded file", Err: err,
		})
		s.internalError(w, err)
		return
	}
	finalRel, err := libRel(lib.Path, placed)
	if err != nil {
		s.internalError(w, err)
		return
	}

	// 8. The record, stamped from the file as it now exists. The witness
	// (meta_mtime/meta_size) has to match this stat or Store.PendingFiles
	// sees the file as needing extraction and the next scan re-runs
	// exiftool over every photo that was just uploaded. last_seen is "now"
	// in the same unit scan.Scan mints generations in, so the purge at the
	// end of a scan that started earlier cannot reach it.
	placedStat, err := os.Stat(placed)
	if err != nil {
		s.internalError(w, err)
		return
	}
	doc.ID = db.NewID()
	doc.Path = finalRel
	if doc.Type == string(config.MediaTypePhoto) {
		// Now that the file has a parent directory, a photo's album can be
		// what a scan of it would say — it has no other source.
		doc.Album = scan.AlbumFromPath(finalRel)
	}
	doc.Mtime = placedStat.ModTime().Unix()
	doc.Size = placedStat.Size()
	doc.Csig = csig
	mtime, size := doc.Mtime, doc.Size
	doc.MetaMtime, doc.MetaSize = &mtime, &size
	doc.LastSeen = time.Now().UnixNano()
	if err := s.store.PutFile(r.Context(), doc); err != nil {
		s.report(r.Context(), telemetry.Signal{
			Event: telemetry.EventUploadFailed, Library: session.Library,
			Path: finalRel, Detail: "placed an uploaded file but could not index it", Err: err,
		})
		s.internalError(w, err)
		return
	}

	// 9. The session has done its job.
	if err := s.store.DeleteUploadSession(r.Context(), session.ID); err != nil {
		s.internalError(w, err)
		return
	}
	s.metrics.UploadFinished(session.Library, metrics.UploadCommitted)
	if viaInbox {
		w.Header().Set("X-Upload-Placement", "inbox")
	}
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, s.committedFile(r, doc))
}

// committedFile renders the new record the way GET /api/files/{id} would,
// so a client sees one shape for a file however it learned about it. A
// failure to re-read falls back to the stored document rather than failing
// a commit that has already succeeded — the file exists and is indexed, and
// the response is the only thing at stake.
func (s *Server) committedFile(r *http.Request, doc db.File) any {
	results, _, err := search.Run(r.Context(), s.store, search.Query{ID: doc.ID})
	if err != nil || len(results) == 0 {
		return doc
	}
	return results[0]
}

// uploadBase is the filename the destination is built from, without its
// extension. It is client-declared and stays that way — layout.Name and
// layout.Render are what make it safe to put in a path — but it must not be
// empty, since a file called ".heic" has no name at all.
func uploadBase(session db.UploadSession) string {
	base := filepath.Base(filepath.FromSlash(session.Filename))
	base = base[:len(base)-len(filepath.Ext(base))]
	if base == "" {
		return session.ID
	}
	return base
}

// libRel converts an absolute path under a library root back to the
// library-relative, slash-separated form the index stores.
func libRel(root, abs string) (string, error) {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return "", err
	}
	if rel == "" || rel == "." {
		return "", errors.New("placed file resolved to the library root")
	}
	return filepath.ToSlash(rel), nil
}
