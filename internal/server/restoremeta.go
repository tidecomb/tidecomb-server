package server

// handleRestoreMetadata backs "Set file metadata from database" on the file
// detail page: it writes the descriptive tags the index holds for a file back
// into the file.
//
// The case it exists for: a file was re-encoded or edited in another tool and
// copied back over the original, and that tool dropped the tags that matter
// here (title, rating, keywords, date, location, chapters). Until something
// re-reads the replaced file — Validate, Refresh, or the next scan, which a
// re-encode always triggers because the size moved — the index still holds
// the old values, and this puts them back. After a re-read it has nothing left
// to restore, because extraction replaces the indexed tags with the file's.
//
// It is an ordinary edit, not a new write path: the patch is built from the
// record and goes through writeTagsFor (the one in-place tag writer) and
// chapterwrite, then scan.RefreshFile re-derives the whole record from the
// file as written — csig, witness, stat, technical metadata — so the index
// and the file agree when the request returns, with no scan needed.
//
// Only fields the record actually holds are written. A tag the file carries
// that the index does not is left alone: this restores, it does not make the
// file a copy of the record.

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"

	"github.com/tidecomb/tidecomb-server/internal/chapterwrite"
	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/geo"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// chapterDurationTolerance is how far the file's length may have moved from
// the length the recorded chapters were made for before they are no longer
// trusted to line up. One second absorbs container rounding and a re-encode's
// last partial frame; anything more means the content was trimmed.
const chapterDurationTolerance = 1.0

// restoredField is one tag written back, with the value as the index had it.
type restoredField struct {
	Field string `json:"field"`
	Value any    `json:"value"`
}

// restoreChapters reports what happened to the chapters. Exactly one of
// Written / Skipped is meaningful; the object is omitted when the record had
// no chapters to offer.
type restoreChapters struct {
	Written int    `json:"written,omitempty"`
	Skipped string `json:"skipped,omitempty"`
}

type restoreMetaResp struct {
	File        *search.Result   `json:"file"`
	Written     []restoredField  `json:"written"`
	Chapters    *restoreChapters `json:"chapters,omitempty"`
	NotRetained []string         `json:"not_retained"`
	Notes       []string         `json:"notes"`
}

func (s *Server) handleRestoreMetadata(w http.ResponseWriter, r *http.Request) {
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	if !caller(r).canWrite(f.Library) {
		jsonError(w, http.StatusForbidden, "write access required")
		return
	}
	lib, err := s.library(r.Context(), f.Library)
	if err != nil {
		s.internalError(w, err)
		return
	}
	kind := fileKind(f, lib)
	if !editableMediaType(kind) {
		jsonError(w, http.StatusBadRequest, "metadata editing is not supported for this file type")
		return
	}

	patch, written := patchFromRecord(f, kind)
	var chapters []chapterwrite.Chapter
	if kind == config.MediaTypeVideo && len(f.Chapters) > 0 {
		for _, c := range f.Chapters {
			chapters = append(chapters, chapterwrite.Chapter{Start: c.Start, Title: c.Title})
		}
	}
	resp := restoreMetaResp{Written: []restoredField{}, NotRetained: []string{}, Notes: []string{}}
	if len(written) == 0 && len(chapters) == 0 {
		resp.File = f
		// Nothing was written, so the record is deliberately not re-read (a
		// re-read makes the file win). Say so: a file replaced on disk still
		// needs "Refresh metadata from file" to pick up its new streams.
		resp.Notes = append(resp.Notes, "The library has no tags recorded for this file, so nothing was written to it "+
			"and the library's record was not re-read. If the file changed on disk, use "+
			"Refresh metadata from file to pick up the change.")
		writeJSON(w, resp)
		return
	}

	if len(written) > 0 {
		if ok, msg := writerAvailable(kind, patch.GPS != nil); !ok {
			jsonError(w, http.StatusServiceUnavailable, msg)
			return
		}
	}
	abs, err := s.absPath(r.Context(), f)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if !pathWritable(lib.Path) {
		jsonError(w, http.StatusConflict,
			"library is not writable by the server: mount it read-write and run the container as a user that owns the media files")
		return
	}

	// Chapters first: chapterwrite remuxes into a new file, and the tag write
	// that follows should land on the file that stays. A chapter problem is a
	// note, not a failure — the tags are what this action is for.
	if len(chapters) > 0 {
		resp.Chapters = s.restoreChapters(r, f, abs, chapters)
	}

	if len(written) > 0 {
		if err := s.timeTagWrite(f.Library, func() (tagwrite.Route, error) {
			return writeTagsFor(kind, abs, patch, s.protection(r))
		}); err != nil {
			s.report(r.Context(), telemetry.Signal{
				Event: writeEvent(err), Library: f.Library, FileID: f.ID,
				Path: f.Path, Detail: "restoring metadata tags", Err: err,
			})
			msg := err.Error()
			if resp.Chapters != nil && resp.Chapters.Written > 0 {
				msg += " (the chapters were already written)"
			}
			jsonError(w, http.StatusUnprocessableEntity, msg)
			return
		}
	}

	// Re-derive the record from the file as written, exactly as every edit
	// does (see handleFileUpdate for why the context outlives the request).
	refreshCtx := context.WithoutCancel(r.Context())
	checked, missing, err := scan.RefreshFile(refreshCtx, s.store, *lib, f.ID)
	if err != nil {
		slog.ErrorContext(refreshCtx, "reindexing after a metadata restore",
			"library", f.Library, "path", f.Path, "err", err)
		jsonError(w, http.StatusInternalServerError, "file written but reindex failed: "+err.Error())
		return
	}
	if checked {
		// A replaced file is a new file as far as integrity goes: retract an
		// old finding if it is whole, raise one if the replacement is short.
		rec := s.newRecorder(refreshCtx, *lib)
		rec.integrity(scan.Incomplete{ID: f.ID, Path: f.Path, Missing: missing})
		rec.close()
		if missing > 0 {
			resp.Notes = append(resp.Notes, fmt.Sprintf(
				"this file is incomplete: it is missing %d bytes its container declares", missing))
		}
	}

	resp.File = f
	if results, _, err := search.Run(r.Context(), s.store, search.Query{ID: f.ID}); err == nil && len(results) > 0 {
		resp.File = &results[0]
	}
	// Trust the re-read, not the request: a field the file could not hold is
	// gone from the record now, and saying it was restored would be false.
	for _, wf := range written {
		if retained(resp.File, wf) {
			resp.Written = append(resp.Written, wf)
		} else {
			resp.NotRetained = append(resp.NotRetained, wf.Field)
		}
	}
	writeJSON(w, resp)
}

// restoreChapters writes the recorded chapters back when the file's length
// still matches the one they were made for, and skips (with the reason)
// otherwise.
func (s *Server) restoreChapters(r *http.Request, f *search.Result, abs string, chapters []chapterwrite.Chapter) *restoreChapters {
	if !chapterwrite.Available() || !mediainfo.Available() {
		return &restoreChapters{Skipped: "ffmpeg is not available on the server"}
	}
	if !chapterwrite.Supported(abs) {
		return &restoreChapters{Skipped: "this container cannot hold chapters — convert it to MP4 first"}
	}
	tech, err := mediainfo.Probe(abs)
	if err != nil {
		return &restoreChapters{Skipped: "could not read the file's length: " + err.Error()}
	}
	if f.Duration == nil || *f.Duration <= 0 {
		return &restoreChapters{Skipped: "the library has no recorded length to compare against"}
	}
	if d := math.Abs(tech.Duration - *f.Duration); d > chapterDurationTolerance {
		return &restoreChapters{Skipped: fmt.Sprintf(
			"the file's length differs from the recorded one by %.1fs, so the chapters may no longer line up", d)}
	}
	if sameChapters(tech.Chapters, chapters) {
		// Already there (a tool that kept chapters but dropped tags): a remux
		// would copy the whole file to change nothing.
		return &restoreChapters{Written: len(chapters)}
	}
	inputs := make([]chapterInput, len(chapters))
	for i, c := range chapters {
		inputs[i] = chapterInput{Start: c.Start, Title: c.Title}
	}
	norm, err := normalizeChapters(inputs, tech.Duration)
	if err != nil {
		return &restoreChapters{Skipped: err.Error()}
	}
	if err := chapterwrite.Write(abs, norm, tech.Duration, f.Rating); err != nil {
		s.report(r.Context(), telemetry.Signal{
			Event: writeEvent(err), Library: f.Library, FileID: f.ID,
			Path: f.Path, Detail: "restoring chapters", Err: err,
		})
		return &restoreChapters{Skipped: err.Error()}
	}
	return &restoreChapters{Written: len(norm)}
}

// sameChapters reports whether the file already carries these chapters, to
// the millisecond chapterwrite stores them at.
func sameChapters(have []mediainfo.Chapter, want []chapterwrite.Chapter) bool {
	if len(have) != len(want) {
		return false
	}
	for i := range have {
		if math.Abs(have[i].Start-want[i].Start) > 0.001 || have[i].Title != want[i].Title {
			return false
		}
	}
	return true
}

// patchFromRecord builds the tag write from what the index holds for f,
// limited to the fields a file of this kind can store (the same limits the
// editor enforces: unsupportedForPhoto, unsupportedForAudio). Absent fields
// stay nil, so the write leaves them untouched in the file.
func patchFromRecord(f *search.Result, kind config.MediaType) (tagPatch, []restoredField) {
	var p tagPatch
	var out []restoredField
	str := func(name string, v *string, dst **string) {
		if v != nil && *v != "" {
			*dst = v
			out = append(out, restoredField{Field: name, Value: *v})
		}
	}
	str("title", f.Title, &p.Title)
	str("comment", f.Comment, &p.Comment)
	str("date", f.Date, &p.Date)
	if kind != config.MediaTypePhoto {
		str("artist", f.Artist, &p.Artist)
		str("album", f.Album, &p.Album)
		str("album_artist", f.AlbumArtist, &p.AlbumArtist)
		str("genre", f.Genre, &p.Genre)
	}
	if kind == config.MediaTypeAudio && f.Track != nil && *f.Track > 0 {
		t := fmt.Sprint(*f.Track)
		p.Track = &t
		out = append(out, restoredField{Field: "track", Value: *f.Track})
	}
	if f.Rating != nil {
		p.Rating = f.Rating
		out = append(out, restoredField{Field: "rating", Value: *f.Rating})
	}
	if len(f.Keywords) > 0 {
		k := slices.Clone(f.Keywords)
		p.Keywords = &k
		out = append(out, restoredField{Field: "keywords", Value: k})
	}
	if kind != config.MediaTypeAudio && f.GPSLat != nil && f.GPSLon != nil {
		g := geo.FormatCoordinates(*f.GPSLat, *f.GPSLon)
		p.GPS = &g
		out = append(out, restoredField{Field: "gps", Value: g})
	}
	return p, out
}

// retained reports whether a written field reads back from the refreshed
// record with the value that was written.
func retained(f *search.Result, wf restoredField) bool {
	eq := func(p *string) bool { return p != nil && *p == wf.Value }
	switch wf.Field {
	case "title":
		return eq(f.Title)
	case "comment":
		return eq(f.Comment)
	case "date":
		return eq(f.Date)
	case "artist":
		return eq(f.Artist)
	case "album":
		return eq(f.Album)
	case "album_artist":
		return eq(f.AlbumArtist)
	case "genre":
		return eq(f.Genre)
	case "track":
		return f.Track != nil && *f.Track == wf.Value
	case "rating":
		return f.Rating != nil && *f.Rating == wf.Value
	case "keywords":
		// As sets: both sides are normalized, but nothing promises the
		// file hands them back in the order they were written.
		want, _ := wf.Value.([]string)
		have := slices.Clone(f.Keywords)
		want = slices.Clone(want)
		slices.Sort(have)
		slices.Sort(want)
		return slices.Equal(have, want)
	case "gps":
		if f.GPSLat == nil || f.GPSLon == nil {
			return false
		}
		return geo.FormatCoordinates(*f.GPSLat, *f.GPSLon) == wf.Value
	}
	return false
}
