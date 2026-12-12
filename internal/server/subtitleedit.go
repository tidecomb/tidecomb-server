package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// subtitleCueInput is one cue in a subtitle-edit request: a start/end
// offset in seconds and the cue's text. Modelled on chapterInput —
// server-side offsets, client sends plain numbers.
type subtitleCueInput struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

// subtitlePatch is the JSON body of PUT /api/files/{id}/subtitles: which
// existing track to replace, its complete new cue list, and an optional
// language override. ReplaceForeign is the once-per-session confirm the
// editor gates behind opening a track this server did not write — see
// subwrite.ErrForeignSubtitles.
type subtitlePatch struct {
	Track          int                `json:"track"`
	Language       string             `json:"language,omitempty"`
	Cues           []subtitleCueInput `json:"cues"`
	ReplaceForeign bool               `json:"replace_foreign,omitempty"`
}

// normalizeSubtitleCues validates a cue-edit request and converts it to
// subwrite.Cue values. Sorting, renumbering, the 100ms minimum span for a
// zero-length/reversed cue, blank-line collapsing and neutralizing "-->"
// inside cue text are all subwrite's own SRT rules (RenderSRT/cleanText,
// exercised on every write) and are not duplicated here — this only
// rejects what would reach ffmpeg as garbage, mirroring the non-finite/
// negative check normalizeChapters already makes on a chapter start.
func normalizeSubtitleCues(in []subtitleCueInput) ([]subwrite.Cue, error) {
	out := make([]subwrite.Cue, 0, len(in))
	for _, c := range in {
		if math.IsNaN(c.Start) || math.IsInf(c.Start, 0) || c.Start < 0 {
			return nil, fmt.Errorf("cue start %v is not a valid offset", c.Start)
		}
		if math.IsNaN(c.End) || math.IsInf(c.End, 0) || c.End < 0 {
			return nil, fmt.Errorf("cue end %v is not a valid offset", c.End)
		}
		out = append(out, subwrite.Cue{
			Start: time.Duration(c.Start * float64(time.Second)),
			End:   time.Duration(c.End * float64(time.Second)),
			Text:  c.Text,
		})
	}
	return out, nil
}

// handleSubtitleUpdate replaces one subtitle track's cues by remuxing with
// ffmpeg (subwrite.WriteTrack — a new file, atomic-renamed over the
// original) and refreshes the database record. Modelled directly on
// handleChapterUpdate: same gate order, same context.WithoutCancel
// reasoning for the reindex (the bytes are already on disk; a dropped
// connection must not strand the index).
//
// Restricted to video and audio — .m4a/.m4b are MP4-family too and
// already on subwrite's write path — never photo.
//
// Editing a track this server did not write requires the caller to set
// replace_foreign explicitly; ErrForeignSubtitles fires exactly as it
// does for internal/transcribe otherwise, per the decision recorded in
// the tracker: a user's subtitles are their data, and the editor's
// once-per-session confirm is what stands in for that opt-in.
func (s *Server) handleSubtitleUpdate(w http.ResponseWriter, r *http.Request) {
	f, lib, ok := s.subtitleTarget(w, r)
	if !ok {
		return
	}

	var patch subtitlePatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if patch.Track < 0 {
		jsonError(w, http.StatusBadRequest, "track must be non-negative")
		return
	}
	cues, err := normalizeSubtitleCues(patch.Cues)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}

	abs, ok := s.subtitleWritable(w, r, f, lib)
	if !ok {
		return
	}

	err = subwrite.WriteTrack(r.Context(), abs, patch.Track, cues, subwrite.EditOptions{
		Language:     patch.Language,
		AllowForeign: patch.ReplaceForeign,
	})
	if err != nil {
		switch {
		case errors.Is(err, subwrite.ErrTrackNotFound):
			// The caller named an ordinal this file does not have — a bad
			// request, not a write failure to report as one.
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		case errors.Is(err, subwrite.ErrForeignSubtitles):
			// A well-formed request refused for lack of the explicit
			// opt-in — the client's remedy is to set replace_foreign, not
			// to retry, so this is a conflict with the track's current
			// (foreign) state rather than a 422 write failure.
			jsonError(w, http.StatusConflict, err.Error())
			return
		}
		s.report(r.Context(), telemetry.Signal{
			Event: writeEvent(err), Library: f.Library, FileID: f.ID,
			Path: f.Path, Detail: "writing subtitle track", Err: err,
		})
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	s.respondReindexed(w, r, f, lib, "a subtitle edit", "file written")
}

// handleSubtitleDelete permanently removes one subtitle track by remuxing
// it out (subwrite.DeleteTrack) and refreshes the database record. Same
// gate order and same context.WithoutCancel reasoning for the reindex as
// handleSubtitleUpdate — the bytes are already on disk, so a dropped
// connection must not strand the index.
//
// track is a query parameter (?track=N), not a JSON body — mirroring GET
// .../subtitles' own ?track= selection, and unlike PUT there is no other
// field to carry in a body. The response is the refreshed MediaFile, the
// same shape PUT returns, so the client can read the new subtitles list
// and pick what to show next without a second fetch.
//
// Unlike handleSubtitleUpdate, there is no ErrForeignSubtitles case to
// map — subwrite.DeleteTrack deliberately carries no foreign-track gate,
// since deleting overwrites no one's transcript content; the editor's own
// irreversible-action confirm dialog is the consent step instead.
func (s *Server) handleSubtitleDelete(w http.ResponseWriter, r *http.Request) {
	f, lib, ok := s.subtitleTarget(w, r)
	if !ok {
		return
	}

	track, err := strconv.Atoi(r.URL.Query().Get("track"))
	if err != nil || track < 0 {
		jsonError(w, http.StatusBadRequest, "track must be a non-negative integer")
		return
	}

	abs, ok := s.subtitleWritable(w, r, f, lib)
	if !ok {
		return
	}

	if err := subwrite.DeleteTrack(r.Context(), abs, track); err != nil {
		if errors.Is(err, subwrite.ErrTrackNotFound) {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.report(r.Context(), telemetry.Signal{
			Event: writeEvent(err), Library: f.Library, FileID: f.ID,
			Path: f.Path, Detail: "deleting subtitle track", Err: err,
		})
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	s.respondReindexed(w, r, f, lib, "a subtitle delete", "track deleted")
}

// subtitleAdd is the JSON body of POST /api/files/{id}/subtitles: the new
// track's language and its cues. There is no track number (a new track is
// always appended last) and no name (see subwrite.AddTrack).
type subtitleAdd struct {
	Language string             `json:"language,omitempty"`
	Cues     []subtitleCueInput `json:"cues"`
	// Imported marks cues that came from a subtitle file the user supplied,
	// so the track is left as theirs rather than marked as this server's.
	Imported bool `json:"imported,omitempty"`
}

// handleSubtitleAdd appends a new subtitle track (subwrite.AddTrack),
// keeping every existing one, and returns the refreshed MediaFile: the new
// track is the last entry of its subtitles array. Same gates and reindex
// as handleSubtitleUpdate. No foreign-track gate, since nothing existing
// is overwritten. An empty cue list or a container that cannot carry the
// track is the caller's to fix, so both are 400s rather than write
// failures.
func (s *Server) handleSubtitleAdd(w http.ResponseWriter, r *http.Request) {
	f, lib, ok := s.subtitleTarget(w, r)
	if !ok {
		return
	}

	var body subtitleAdd
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	cues, err := normalizeSubtitleCues(body.Cues)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}

	abs, ok := s.subtitleWritable(w, r, f, lib)
	if !ok {
		return
	}

	if err := subwrite.AddTrack(r.Context(), abs, cues, body.Language, body.Imported); err != nil {
		if errors.Is(err, subwrite.ErrNoCues) || errors.Is(err, subwrite.ErrUnsupportedContainer) {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.report(r.Context(), telemetry.Signal{
			Event: writeEvent(err), Library: f.Library, FileID: f.ID,
			Path: f.Path, Detail: "adding subtitle track", Err: err,
		})
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	s.respondReindexed(w, r, f, lib, "a subtitle add", "track added")
}

// subtitleTarget resolves the file a subtitle write names and applies the
// gates every subtitle write shares, in their order: the file exists, the
// caller may write its library, it is video or audio (never photo), and
// ffmpeg is present. ok is false once an error has been written.
func (s *Server) subtitleTarget(w http.ResponseWriter, r *http.Request) (f *search.Result, lib *config.Library, ok bool) {
	f = s.fileByID(w, r)
	if f == nil {
		return nil, nil, false
	}
	if !caller(r).canWrite(f.Library) {
		jsonError(w, http.StatusForbidden, "write access required")
		return nil, nil, false
	}
	lib, err := s.library(r.Context(), f.Library)
	if err != nil {
		s.internalError(w, err)
		return nil, nil, false
	}
	kind := fileKind(f, lib)
	if kind != config.MediaTypeVideo && kind != config.MediaTypeAudio {
		jsonError(w, http.StatusBadRequest, "subtitle editing is supported for video and audio files only")
		return nil, nil, false
	}
	if !subwrite.Available() {
		jsonError(w, http.StatusServiceUnavailable, "ffmpeg is not available on the server")
		return nil, nil, false
	}
	return f, lib, true
}

// subtitleWritable resolves f's absolute path and refuses a library the
// server cannot write. ok is false once an error has been written.
func (s *Server) subtitleWritable(w http.ResponseWriter, r *http.Request, f *search.Result, lib *config.Library) (abs string, ok bool) {
	abs, err := s.absPath(r.Context(), f)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return "", false
	}
	if !pathWritable(lib.Path) {
		jsonError(w, http.StatusConflict,
			"library is not writable by the server: mount it read-write and run the container as a user that owns the media files")
		return "", false
	}
	return abs, true
}

// respondReindexed refreshes f's record after a subtitle write and replies
// with the refreshed MediaFile, so the client reads the new subtitles list
// without a second fetch. The reindex runs under context.WithoutCancel, as
// in handleFileUpdate/handleChapterUpdate: the bytes are already on disk,
// so a dropped connection must not abort it and strand the index out of
// step with the file. what names the write in the log ("a subtitle edit"),
// done in the error ("file written").
func (s *Server) respondReindexed(w http.ResponseWriter, r *http.Request, f *search.Result, lib *config.Library, what, done string) {
	refreshCtx := context.WithoutCancel(r.Context())
	if _, _, err := scan.RefreshFile(refreshCtx, s.store, *lib, f.ID); err != nil {
		slog.ErrorContext(refreshCtx, "reindexing after "+what,
			"library", f.Library, "path", f.Path, "err", err)
		jsonError(w, http.StatusInternalServerError, done+" but reindex failed: "+err.Error())
		return
	}

	results, _, err := search.Run(r.Context(), s.store, search.Query{ID: f.ID})
	if err == nil && len(results) > 0 {
		writeJSON(w, results[0])
		return
	}
	writeJSON(w, f)
}
