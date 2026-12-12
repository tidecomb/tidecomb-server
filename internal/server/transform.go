package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/photowrite"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// transformRequest is the body of POST /api/files/{id}/transform: a turn in
// degrees clockwise, relative to how the picture is shown now.
type transformRequest struct {
	Rotate int `json:"rotate"`
}

type transformResponse struct {
	File  *search.Result `json:"file"`
	Notes []string       `json:"notes"`
}

// lockFile serializes the writes to one file that read it first. A rotation
// composes with the orientation already there, so two running together
// would turn the picture once.
func (s *Server) lockFile(id string) (unlock func()) {
	v, _ := s.fileLocks.LoadOrStore(id, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// handleTransform rotates a photo by its orientation flag, leaving the
// picture data alone (TC-0242), and re-indexes it. Video is not supported
// yet; audio never will be.
func (s *Server) handleTransform(w http.ResponseWriter, r *http.Request) {
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	t, e := s.writeAccess(r.Context(), caller(r), f)
	if e != nil {
		s.fail(w, e)
		return
	}
	if t.kind != config.MediaTypePhoto {
		jsonError(w, http.StatusBadRequest, "rotation is supported for photos only")
		return
	}
	var req transformRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Rotate != 90 && req.Rotate != -90 && req.Rotate != 180 {
		jsonError(w, http.StatusBadRequest, "rotate must be 90, -90 or 180")
		return
	}
	if !photowrite.Available() {
		jsonError(w, http.StatusServiceUnavailable, "exiftool is not available on the server")
		return
	}
	if e := s.mount(t); e != nil {
		s.fail(w, e)
		return
	}
	if e := s.rotatePhoto(r.Context(), t, req.Rotate); e != nil {
		s.fail(w, e)
		return
	}
	results, _, err := search.Run(r.Context(), s.store, search.Query{ID: f.ID})
	if err == nil && len(results) > 0 {
		f = &results[0]
	}
	writeJSON(w, transformResponse{File: f, Notes: []string{}})
}

// rotatePhoto turns the photo t, which has passed the write gates.
func (s *Server) rotatePhoto(ctx context.Context, t *writeTarget, degrees int) *apiError {
	f := t.f
	defer s.lockFile(f.ID)()

	// A refusal comes before anything is written.
	if err := photowrite.CheckRotatable(t.abs); err != nil {
		return refuse(http.StatusUnprocessableEntity, err.Error())
	}

	// See reindexAfterWrite: from the first write on, a dropped connection
	// must not leave the record behind the file.
	ctx = context.WithoutCancel(ctx)

	// Rotating moves mtime, so a photo with no date in a library that takes
	// one from mtime must get it now, from the mtime it has had all along.
	// The re-read after the write never backfills.
	if _, _, err := scan.RefreshFile(ctx, s.store, *t.lib, f.ID); err != nil {
		return refuse(http.StatusUnprocessableEntity, err.Error())
	}

	if err := photowrite.Rotate(t.abs, degrees); err != nil {
		var no *photowrite.NotRotatableError
		if !errors.As(err, &no) {
			s.report(ctx, telemetry.Signal{
				Event: writeEvent(err), Library: f.Library, FileID: f.ID,
				Path: f.Path, Detail: "rotating a photo", Err: err,
			})
		}
		return refuse(http.StatusUnprocessableEntity, err.Error())
	}
	if err := scan.RefreshFileKeepDate(ctx, s.store, *t.lib, f.ID); err != nil {
		slog.ErrorContext(ctx, "reindexing after a rotation",
			"library", f.Library, "path", f.Path, "err", err)
		return refuse(http.StatusInternalServerError, "file written but reindex failed: "+err.Error())
	}
	return nil
}
