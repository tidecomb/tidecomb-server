package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/editlist"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/photowrite"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
	"github.com/tidecomb/tidecomb-server/internal/thumbembed"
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

// lockFile serializes the writes to one file that read it first: rotations and
// tag edits. A rotation composes with the orientation already there, so two
// running together would turn the picture once.
func (s *Server) lockFile(id string) (unlock func()) {
	v, _ := s.fileLocks.LoadOrStore(id, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// handleTransform rotates a photo or video by its orientation flag, leaving the
// picture data alone (TC-0242), and re-indexes it.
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
	if t.kind != config.MediaTypePhoto && t.kind != config.MediaTypeVideo {
		jsonError(w, http.StatusBadRequest, "rotation is supported for photos and videos only")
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
	if t.kind == config.MediaTypePhoto && !photowrite.Available() {
		jsonError(w, http.StatusServiceUnavailable, "exiftool is not available on the server")
		return
	}
	if e := s.mount(t); e != nil {
		s.fail(w, e)
		return
	}
	notes := []string{}
	if t.kind == config.MediaTypeVideo {
		notes, e = s.rotateVideo(r.Context(), t, req.Rotate, s.protection(r))
	} else {
		e = s.rotatePhoto(r.Context(), t, req.Rotate)
	}
	if e != nil {
		s.fail(w, e)
		return
	}
	results, _, err := search.Run(r.Context(), s.store, search.Query{ID: f.ID})
	if err == nil && len(results) > 0 {
		f = &results[0]
	}
	writeJSON(w, transformResponse{File: f, Notes: notes})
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
	return s.reindexRotated(ctx, t)
}

// reindexRotated re-reads a file a rotation has written, without a date
// backfill.
func (s *Server) reindexRotated(ctx context.Context, t *writeTarget) *apiError {
	if err := scan.RefreshFileKeepDate(ctx, s.store, *t.lib, t.f.ID); err != nil {
		slog.ErrorContext(ctx, "reindexing after a rotation",
			"library", t.f.Library, "path", t.f.Path, "err", err)
		return refuse(http.StatusInternalServerError, "file written but reindex failed: "+err.Error())
	}
	return nil
}

// noteCoverKept tells the person why a rotated video's thumbnail did not turn.
const noteCoverKept = "The video was rotated, but the cover picture embedded in it could not be, " +
	"so its thumbnail still shows the old way up."

// rotateVideo turns the video t, which has passed the write gates, by its
// display matrix (mp4tags.Turn). The matrix does not touch an embedded cover,
// which is what the thumbnail shows, so the cover is turned too: that takes a
// remux, with the matrix written to the remuxed copy so that both land in one
// rename. Without a cover the few bytes are overwritten where they are. So they
// are in a .mov with one, because ffmpeg drops a .mov's cover.
func (s *Server) rotateVideo(ctx context.Context, t *writeTarget, degrees int, protect tagwrite.Protection) ([]string, *apiError) {
	f := t.f
	notes := []string{}
	unprocessable := func(err error) ([]string, *apiError) {
		return nil, refuse(http.StatusUnprocessableEntity, err.Error())
	}
	ext := strings.ToLower(filepath.Ext(t.abs))
	if ext != ".mp4" && ext != ".m4v" && ext != ".mov" {
		return unprocessable(errors.New("only MP4, M4V and MOV videos can be rotated. Convert to MP4 first"))
	}
	defer s.lockFile(f.ID)()

	// A refusal comes before anything is written.
	if _, err := mp4tags.PlanTurn(t.abs, degrees); err != nil {
		return unprocessable(err)
	}
	covers, err := mp4tags.CoverCount(t.abs)
	if err != nil {
		return unprocessable(err)
	}
	if covers > 0 && !(thumbembed.Available() && mediainfo.Available() && tagwrite.Available()) {
		return nil, refuse(http.StatusServiceUnavailable,
			"rotating a video with a cover picture needs ffmpeg and kid3-cli on the server")
	}

	// From here on as in rotatePhoto: finish what was started, and settle an
	// owed date backfill from the mtime the file has had all along.
	ctx = context.WithoutCancel(ctx)
	if _, _, err := scan.RefreshFile(ctx, s.store, *t.lib, f.ID); err != nil {
		return unprocessable(err)
	}

	// Planned again, because the refresh may have rewritten the file (its
	// tags, a backfilled date, a default thumbnail).
	turn, err := mp4tags.PlanTurn(t.abs, degrees)
	if err != nil {
		return unprocessable(err)
	}
	if covers, err = mp4tags.CoverCount(t.abs); err != nil {
		return unprocessable(err)
	}
	remuxCover := false
	var tech *mediainfo.Tech
	if mediainfo.Available() {
		if tech, err = mediainfo.Probe(t.abs); err != nil {
			return unprocessable(err)
		}
		// The pictures of a chapter track read as covers too. A remux would
		// make real covers of them, so a file with any is patched in place.
		if n := len(thumbembed.CoverStreams(tech)); n > 0 {
			remuxCover = ext != ".mov" && n == covers
			if !remuxCover {
				notes = append(notes, noteCoverKept)
			}
		}
	}

	switch {
	case remuxCover:
		// ffmpeg would write the repeat into the file for good.
		if replays, _ := editlist.Replays(t.abs); replays {
			return unprocessable(errors.New("this video's edit list plays the same part twice; use Repair file first"))
		}
		located := tech.Tags["location"] != "" && photowrite.Available()
		err = thumbembed.TurnCovers(ctx, t.abs, tech, thumbembed.TurnOptions{
			Degrees:       degrees,
			ChapterTracks: turn.ChapterTracks,
			Fixup: func(tmp string) error {
				if located {
					if err := photowrite.CopyLocation(t.abs, tmp); err != nil {
						return err
					}
				}
				if err := turn.WriteTo(tmp); err != nil {
					return err
				}
				if m, err := mp4tags.MissingBytes(tmp); err != nil || m != 0 {
					return fmt.Errorf("the rotated copy failed its integrity check (missing %d bytes, %v)", m, err)
				}
				return nil
			},
		})
	case protect == tagwrite.Always:
		err = replaceViaCopy(t.abs, func(tmp *os.File, size int64) error {
			return copyPrefix(tmp, t.abs, size)
		}, turn.WriteTo)
	default:
		err = turn.WriteTo(t.abs)
	}
	if err != nil {
		event := writeEvent(err)
		if errors.Is(err, mp4tags.ErrNotRestored) && !remuxCover && protect != tagwrite.Always {
			event = telemetry.EventWriteTorn
		}
		s.report(ctx, telemetry.Signal{
			Event: event, Library: f.Library, FileID: f.ID,
			Path: f.Path, Detail: "rotating a video", Err: err,
		})
		return unprocessable(err)
	}
	s.fallbacks.drop(f.ID)
	if e := s.reindexRotated(ctx, t); e != nil {
		return nil, e
	}
	return notes, nil
}
