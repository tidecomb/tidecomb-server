package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/chapterwrite"
	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/keywords"
	"github.com/tidecomb/tidecomb-server/internal/photowrite"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/tagwriter"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// tagPatch is the JSON body of a metadata edit. Each field is optional:
// a nil pointer leaves that tag unchanged, an empty string clears it.
// Rating is 0-5 stars (0 clears the rating).
//
// It is shared by every kind, but not every field applies to every kind:
// see photoFieldsFrom / unsupportedForPhoto.
type tagPatch struct {
	Title       *string   `json:"title"`
	Artist      *string   `json:"artist"`
	Album       *string   `json:"album"`
	AlbumArtist *string   `json:"album_artist"`
	Genre       *string   `json:"genre"`
	Comment     *string   `json:"comment"`
	Date        *string   `json:"date"`
	Track       *string   `json:"track"`
	Rating      *int      `json:"rating"`
	Keywords    *[]string `json:"keywords"` // nil = unchanged; non-nil replaces the whole list
	// GPS is the capture location, latitude first, in decimal degrees —
	// "41.40338, 2.17403". One field rather than two because it is pasted
	// as a unit; see internal/geo.ParseCoordinates for the accepted forms
	// and internal/geo/coords.go for why the lat/lon order is interpreted
	// in exactly one place. An empty string clears it.
	//
	// Photos and video. ⚠️ Not audio: an .m4a is the same container and
	// could physically hold the atoms, but a capture location on a music
	// file is not a fact about anything, and offering it would put a field
	// in the UI that means nothing. See unsupportedForAudio.
	GPS *string `json:"gps"`

	// The catalog ids (TC-0228) are written only by online artwork lookup,
	// with the id of the release whose cover it embedded; they are never
	// read from a request body, so PATCH /api/files/{id} cannot set them.
	MusicBrainzReleaseGroupID *string `json:"-"`
	ITunesCollectionID        *string `json:"-"`
}

// normKeywords normalizes an optional keyword list for writing: nil (leave
// unchanged) passes through as nil, otherwise the list is canonicalized so
// what gets written to the file matches what search indexes.
func normKeywords(p *[]string) *[]string {
	if p == nil {
		return nil
	}
	n := keywords.Normalize(*p)
	return &n
}

// tagFieldsFrom builds the kid3-cli write set for a video/audio edit.
func tagFieldsFrom(p tagPatch) tagwrite.Fields {
	return tagwrite.Fields{
		Title:       p.Title,
		Artist:      p.Artist,
		Album:       p.Album,
		AlbumArtist: p.AlbumArtist,
		Genre:       p.Genre,
		Comment:     p.Comment,
		Date:        p.Date,
		Track:       p.Track,
		Rating:      p.Rating,
		Keywords:    normKeywords(p.Keywords),

		MusicBrainzReleaseGroupID: p.MusicBrainzReleaseGroupID,
		ITunesCollectionID:        p.ITunesCollectionID,
	}
}

// photoFieldsFrom builds the exiftool write set for a photo edit, keeping
// only the fields a photo can round-trip. The others are dropped rather
// than written: internal/photometa never reads them back, so writing them
// would look like it worked until the next rescan discarded them.
func photoFieldsFrom(p tagPatch) photowrite.Fields {
	return photowrite.Fields{
		Title:    p.Title,
		Comment:  p.Comment,
		Date:     p.Date,
		Rating:   p.Rating,
		Keywords: normKeywords(p.Keywords),
		GPS:      p.GPS,
	}
}

// dropUnchangedPhotoDate removes a date that is the one the record already
// shows, so editing a title does not rewrite the date.
//
// ⚠️ The edit form (and any client that echoes the record) sends every field
// back, including the untouched date. A photo's stored date can carry
// fractional seconds and a UTC offset ("2026-04-20 13:21:48.949-07:00") that
// EXIF's date-time cannot hold: rewriting it would either be rejected as an
// invalid date or, accepted, would cut the date down to whole seconds in the
// file. A date the caller actually changed still goes through. Photos only:
// a video's date is written to a different atom by a different tool, and
// nothing there rejects what the record shows.
func dropUnchangedPhotoDate(p *tagPatch, stored *string) {
	if p.Date != nil && stored != nil && *stored != "" && strings.TrimSpace(*p.Date) == strings.TrimSpace(*stored) {
		p.Date = nil
	}
}

// unsupportedForPhoto names the fields set in p that a photo file cannot
// store. album is included because a photo's album is synthesized from its
// parent directory at scan time (scan.albumFromPath), not read from the
// file, so writing one could never survive.
func unsupportedForPhoto(p tagPatch) []string {
	var bad []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"artist", p.Artist != nil},
		{"album", p.Album != nil},
		{"album_artist", p.AlbumArtist != nil},
		{"genre", p.Genre != nil},
		{"track", p.Track != nil},
	} {
		if f.set {
			bad = append(bad, f.name)
		}
	}
	return bad
}

// unsupportedForAudio names the fields set in p that an audio file cannot
// store. It is the mirror of unsupportedForPhoto, and today it has one
// member: a capture location.
//
// ⚠️ This used to reject a location for video as well, on the recorded
// grounds that the coordinate lives in an atom kid3/TagLib cannot reach, so
// writing one "means an ffmpeg remux of the whole file" and is "a different
// cost class from a few bytes of EXIF". Both halves were wrong, measured
// 2026-08-27: exiftool writes the QuickTime location atoms directly, in
// 2.27 s on a 0.94 GB MP4 against 5.6 s for the remux it supposedly needed —
// and a photo write already copies the whole file too, so it was never a
// different cost class. Video is now writable; see photowrite.WriteLocation.
//
// Audio still is not, and that is a product decision rather than a technical
// one: an .m4a could hold the atoms, but a capture location on a music file
// is not a fact about anything.
func unsupportedForAudio(p tagPatch) []string {
	if p.GPS != nil {
		return []string{"gps"}
	}
	return nil
}

// writerAvailable reports whether the external tool that writes this kind
// is installed, with a message naming the missing one.
func writerAvailable(kind config.MediaType, needsLocation bool) (bool, string) {
	if kind == config.MediaTypePhoto {
		if !photowrite.Available() {
			return false, "exiftool is not available on the server"
		}
		return true, ""
	}
	if !tagwrite.Available() {
		return false, "kid3-cli is not available on the server"
	}
	// A video location is written with exiftool, not kid3, so a server with
	// only one of the two can do part of this edit and must say so rather
	// than reporting a write that silently skipped the coordinate.
	if needsLocation && !photowrite.Available() {
		return false, "exiftool is not available on the server (it is what writes a video location)"
	}
	return true, ""
}

// timeTagWrite runs a tag write, times it, and records which path it took.
//
// One helper for all three call sites (single edit, bulk edit, set-date) so the
// measurement cannot drift between them, and so no caller has to remember that
// a photo write has no route to report.
func (s *Server) timeTagWrite(library string, write func() (tagwrite.Route, error)) error {
	start := time.Now()
	route, err := write()
	if route != "" {
		s.metrics.TagWrite(library, string(route), time.Since(start).Seconds())
	}
	return err
}

// writeEvent separates a write that changed nothing from one that damaged the
// file. Both are failures; only one means the media itself is gone, and a user
// reading their diagnostics needs to know which happened to them.
func writeEvent(err error) string {
	// Only a write that *caused* the damage is write_torn. A file that was
	// already incomplete is an ordinary failed write — reporting it as torn
	// would fire the alert that means "this storage is losing writes now" for
	// a file some interrupted copy truncated long ago.
	if errors.Is(err, tagwrite.ErrTorn) && !errors.Is(err, tagwrite.ErrIncomplete) {
		return telemetry.EventWriteTorn
	}
	return telemetry.EventWriteFailed
}

// writeTagsFor writes the patch into the file with the writer for its
// kind: exiftool (EXIF/XMP) for photos, kid3-cli (MP4 ilst atoms, with the
// keys-format self-heal) for video and audio. The caller has already
// established the kind is editable and the mount is writable.
func writeTagsFor(kind config.MediaType, abs string, p tagPatch, protect tagwrite.Protection) (tagwrite.Route, error) {
	if kind == config.MediaTypePhoto {
		// exiftool always writes via a temp and a rename, so a photo edit has
		// no route to choose between.
		return "", photowrite.Write(abs, photoFieldsFrom(p))
	}
	route, err := tagwriter.WriteNormalizing(abs, tagFieldsFrom(p), protect)
	if err != nil {
		return route, err
	}
	// A location is a second write with a second tool, because kid3 cannot
	// reach the QuickTime atoms it lives in. It runs last so that the write
	// this feature exists for is the one that lands — the two are in fact
	// order-independent (each preserves the other's tags, verified), but
	// depending on that would be depending on a detail of two third-party
	// tools rather than on anything either of them promises.
	if kind == config.MediaTypeVideo && p.GPS != nil {
		if err := photowrite.WriteLocation(abs, *p.GPS); err != nil {
			return route, err
		}
	}
	return route, nil
}

// handleFileUpdate writes edited descriptive metadata back into the
// media file and refreshes the database record. Editing requires library
// write access (admin role / global admin) and a writable mount. The
// writer is chosen by the file's own kind — kid3-cli for video/audio
// (MP4-container ilst tags, edited in place), exiftool for photos
// (EXIF/XMP) — and photos accept a narrower field set.
//
// The gates and the write are writeTagPatch, which online artwork lookup
// calls too (TC-0228).
func (s *Server) handleFileUpdate(w http.ResponseWriter, r *http.Request) {
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	t, e := s.writeAccess(r.Context(), caller(r), f)
	if e != nil {
		s.fail(w, e)
		return
	}
	if !editableMediaType(t.kind) {
		jsonError(w, http.StatusBadRequest, "metadata editing is not supported for this file type")
		return
	}
	var patch tagPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if e := s.writeTagPatch(r.Context(), t, patch, s.protection(r), "writing metadata tags"); e != nil {
		s.fail(w, e)
		return
	}

	// Return the refreshed record so the UI reflects exactly what was
	// re-read from the file.
	results, _, err := search.Run(r.Context(), s.store, search.Query{ID: f.ID})
	if err == nil && len(results) > 0 {
		writeJSON(w, results[0])
		return
	}
	writeJSON(w, f)
}

// writeTagPatch validates patch for the file's kind, checks the tools and the
// mount, writes it, and re-indexes the file. t comes from writeAccess, and
// the caller has already refused a kind that is not editable. detail names
// the write in a failure's event ("writing metadata tags").
//
// It is the core of handleFileUpdate, and the one way online artwork lookup
// writes fields (TC-0228): the same validation, tool check, offline, trash
// and mount gates, the same event on failure, the same re-index.
func (s *Server) writeTagPatch(ctx context.Context, t *writeTarget, patch tagPatch, protect tagwrite.Protection, detail string) *apiError {
	f, kind := t.f, t.kind
	if patch.Rating != nil && (*patch.Rating < 0 || *patch.Rating > 5) {
		return refuse(http.StatusBadRequest, "rating must be between 0 and 5")
	}
	if kind == config.MediaTypePhoto {
		dropUnchangedPhotoDate(&patch, f.Date)
		// Reject rather than silently drop: the kind-aware UI never sends
		// these, so one arriving means the caller is confused about what a
		// photo can store, and a silent drop would look like a failed edit.
		if bad := unsupportedForPhoto(patch); len(bad) > 0 {
			return refuse(http.StatusBadRequest,
				"these fields cannot be stored in a photo: "+strings.Join(bad, ", "))
		}
		// Dates and coordinates are validated up front so a malformed one is
		// a bad request rather than a write failure.
		if err := photoFieldsFrom(patch).Validate(); err != nil {
			return refuse(http.StatusBadRequest, err.Error())
		}
	} else if kind == config.MediaTypeAudio {
		if bad := unsupportedForAudio(patch); len(bad) > 0 {
			return refuse(http.StatusBadRequest,
				"these fields cannot be written to an audio file: "+strings.Join(bad, ", "))
		}
	} else if patch.GPS != nil {
		// Video: validate the coordinate up front, for the same reason the
		// photo branch does — a malformed one is a bad request, not a write
		// that fails halfway through a file.
		if err := photowrite.ValidateLocation(*patch.GPS); err != nil {
			return refuse(http.StatusBadRequest, err.Error())
		}
	}

	// ⚠️ Checked here rather than before the body is read: which tools this
	// edit needs depends on the patch, since a video location is written with
	// exiftool while the rest of a video edit is kid3.
	if ok, msg := writerAvailable(kind, patch.GPS != nil); !ok {
		return refuse(http.StatusServiceUnavailable, msg)
	}
	if e := s.mount(t); e != nil {
		return e
	}

	// A cover rotation copies the file and renames the copy into place, which
	// would undo a rating written in between.
	defer s.lockFile(f.ID)()

	if err := s.timeTagWrite(f.Library, func() (tagwrite.Route, error) {
		return writeTagsFor(kind, t.abs, patch, protect)
	}); err != nil {
		// Surface the writer's message (permission, unsupported file,
		// etc.) — it is operator-actionable, not sensitive.
		s.report(ctx, telemetry.Signal{
			Event: writeEvent(err), Library: f.Library, FileID: f.ID,
			Path: f.Path, Detail: detail, Err: err,
		})
		return refuse(http.StatusUnprocessableEntity, err.Error())
	}
	return s.reindexAfterWrite(ctx, t, "reindexing after a metadata edit")
}

// reindexAfterWrite re-reads a file the server has just written.
//
// context.WithoutCancel: the bytes are already on disk by this point, so
// a client that hangs up now (the rating widget firing several PATCHes
// and cancelling the losers, a closed tab, a slow reindex on a large
// file that outlasts the connection) must not abort the reindex too —
// that would leave the write on disk and the DB/search index
// permanently out of step, which looks to the user like the edit never
// took, forever, until something else re-scans the file. See
// TC-0120.
func (s *Server) reindexAfterWrite(ctx context.Context, t *writeTarget, what string) *apiError {
	refreshCtx := context.WithoutCancel(ctx)
	if _, _, err := scan.RefreshFile(refreshCtx, s.store, *t.lib, t.f.ID); err != nil {
		// The file was written; only the re-index failed. Report it so
		// the mismatch is visible rather than silently generic.
		slog.ErrorContext(refreshCtx, what,
			"library", t.f.Library, "path", t.f.Path, "err", err)
		return refuse(http.StatusInternalServerError, "file written but reindex failed: "+err.Error())
	}
	return nil
}

// chapterInput is one chapter in a chapter-edit request: a start offset
// in seconds and an optional title. Ends are derived server-side
// (chapters partition the timeline), so the client does not send them.
type chapterInput struct {
	Start float64 `json:"start"`
	Title string  `json:"title"`
}

// chapterPatch is the JSON body of a chapter edit: the full desired
// chapter list (an empty list clears all chapters).
type chapterPatch struct {
	Chapters []chapterInput `json:"chapters"`
}

// handleChapterUpdate replaces a video file's chapters by remuxing with
// ffmpeg (a new file, atomic-renamed over the original) and refreshes the
// database record. Like tag editing it requires library write access and
// a writable mount, but is restricted to video libraries — that is where
// chapters are surfaced. A tag rating is re-applied after the remux
// because ffmpeg's mov muxer drops the 'rate' atom.
func (s *Server) handleChapterUpdate(w http.ResponseWriter, r *http.Request) {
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
	if fileKind(f, lib) != config.MediaTypeVideo {
		jsonError(w, http.StatusBadRequest, "chapter editing is supported for video files only")
		return
	}
	if !chapterwrite.Available() {
		jsonError(w, http.StatusServiceUnavailable, "ffmpeg is not available on the server")
		return
	}

	var patch chapterPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	duration := 0.0
	if f.Duration != nil {
		duration = *f.Duration
	}
	chapters, err := normalizeChapters(patch.Chapters, duration)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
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

	// Preserve the rating across the remux (ffmpeg drops the 'rate'
	// atom); it is re-applied as a tag afterward.
	restoreRating := f.Rating

	if err := chapterwrite.Write(abs, chapters, duration, restoreRating); err != nil {
		s.report(r.Context(), telemetry.Signal{
			Event: writeEvent(err), Library: f.Library, FileID: f.ID,
			Path: f.Path, Detail: "writing chapters", Err: err,
		})
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	// See the identical context.WithoutCancel note in handleFileUpdate: the
	// chapters are already on disk, so a dropped connection must not abort
	// the reindex and strand the DB out of step with the file.
	refreshCtx := context.WithoutCancel(r.Context())
	if _, _, err := scan.RefreshFile(refreshCtx, s.store, *lib, f.ID); err != nil {
		slog.ErrorContext(refreshCtx, "reindexing after a chapter edit",
			"library", f.Library, "path", f.Path, "err", err)
		jsonError(w, http.StatusInternalServerError, "file written but reindex failed: "+err.Error())
		return
	}

	results, _, err := search.Run(r.Context(), s.store, search.Query{ID: f.ID})
	if err == nil && len(results) > 0 {
		writeJSON(w, results[0])
		return
	}
	writeJSON(w, f)
}

// normalizeChapters validates and orders a chapter edit: starts must be
// finite and non-negative, and (when the duration is known) before the
// end of the file. Chapters are sorted by start and exact-duplicate
// starts are dropped (MP4 anchors the first chapter at 0 regardless).
func normalizeChapters(in []chapterInput, duration float64) ([]chapterwrite.Chapter, error) {
	sorted := append([]chapterInput(nil), in...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Start < sorted[j].Start })

	out := make([]chapterwrite.Chapter, 0, len(sorted))
	var last float64 = -1
	for _, c := range sorted {
		if math.IsNaN(c.Start) || math.IsInf(c.Start, 0) || c.Start < 0 {
			return nil, fmt.Errorf("chapter start %v is not a valid offset", c.Start)
		}
		if duration > 0 && c.Start >= duration {
			return nil, fmt.Errorf("chapter start %.3fs is at or past the end of the file (%.3fs)", c.Start, duration)
		}
		if len(out) > 0 && c.Start == last {
			continue // exact-duplicate start; keep the first
		}
		out = append(out, chapterwrite.Chapter{Start: c.Start, Title: c.Title})
		last = c.Start
	}
	return out, nil
}
