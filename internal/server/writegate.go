package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// The gates every write to one file's bytes passes, shared by the handlers
// that write (handleFileUpdate, handleArtworkSet) and by online artwork
// lookup, which applies a candidate through the same cores rather than by
// looping back over HTTP (TC-0228, "Writes must not loop back over HTTP").
// A gate that one path checked and the other forgot would be a write the
// API refuses but a lookup makes.

// apiError is a refusal or failure with the status a handler answers. A
// core returns one instead of writing the response, so a caller that is
// not a single request (a lookup's apply, stage 5's job) can report it its
// own way.
type apiError struct {
	Code int
	Msg  string
	// Err, when set on a 500 with no Msg, is logged and answered as the
	// generic "internal error", the way internalError does.
	Err error
}

func (e *apiError) Error() string {
	if e.Msg == "" && e.Err != nil {
		return e.Err.Error()
	}
	return e.Msg
}

func refuse(code int, msg string) *apiError { return &apiError{Code: code, Msg: msg} }

func internalErr(err error) *apiError {
	return &apiError{Code: http.StatusInternalServerError, Err: err}
}

// fail answers e.
func (s *Server) fail(w http.ResponseWriter, e *apiError) {
	if e.Msg == "" && e.Err != nil {
		s.internalError(w, e.Err)
		return
	}
	jsonError(w, e.Code, e.Msg)
}

// writeTarget is a file a caller may write, resolved once.
type writeTarget struct {
	f    *search.Result
	lib  *config.Library
	kind config.MediaType
	abs  string // set by mount
}

// writeAccess is the first gate: the caller holds write access to the
// file's library (403 otherwise). fileByID has already 404'd a file the
// caller cannot read, so ids cannot be probed through the 403.
func (s *Server) writeAccess(ctx context.Context, id identity, f *search.Result) (*writeTarget, *apiError) {
	if !id.canWrite(f.Library) {
		return nil, refuse(http.StatusForbidden, "write access required")
	}
	lib, err := s.library(ctx, f.Library)
	if err != nil {
		return nil, internalErr(err)
	}
	return &writeTarget{f: f, lib: lib, kind: fileKind(f, lib)}, nil
}

const errNotWritable = "library is not writable by the server: mount it read-write and run the container as a user that owns the media files"

// mount is the gate just before the bytes are touched: the library is
// online (409), the record does not point into the library's trash (409;
// the trash is never indexed, so such a record is a bug, and writing there
// would edit a file the user has thrown away), and the mount is writable
// (409). It sets t.abs.
//
// Offline is checked before writability so an unmounted library says
// "offline", not "not writable" (an access(2) on a missing path fails too).
func (s *Server) mount(t *writeTarget) *apiError {
	if err := config.CheckPathExists(t.lib.Path); err != nil {
		return refuse(http.StatusConflict, "library is offline: mount it to change files")
	}
	abs, err := safeJoin(t.lib.Path, t.f.Path)
	if err != nil {
		return refuse(http.StatusNotFound, err.Error())
	}
	if _, err := trash.Rel(t.lib.Path, abs); errors.Is(err, trash.ErrAlreadyTrashed) {
		return refuse(http.StatusConflict, "this file is in the library's trash")
	}
	if !pathWritable(t.lib.Path) {
		return refuse(http.StatusConflict, errNotWritable)
	}
	t.abs = abs
	return nil
}
