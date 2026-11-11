package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/keywords"
	"github.com/tidecomb/tidecomb-server/internal/photowrite"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/tagwriter"
)

// maxBatch caps how many files one bulk operation may touch. The apply
// is synchronous, so this bounds request time; larger selections must be
// narrowed by the user. (Background jobs are a future enhancement.)
const maxBatch = 2000

// maxLocationBytes caps the total video bytes one bulk location write may
// rewrite. See the guard in handleBatchUpdate for the arithmetic.
const maxLocationBytes = 4 << 30

// maxDistinct caps how many distinct values the summary reports per field
// (enough to populate a dropdown without unbounded payloads).
const maxDistinct = 50

// batchQuery is the "all matching" selector: the same filter params a
// caller sent to /api/search, as a JSON object rather than a query string.
//
// ⚠️ It used to be a struct listing a *subset* of those params — no kind, no
// date range, no bbox, no duration, no libraries. Anything it did not name
// was silently dropped, so "select all matching" under a date filter applied
// to everything matching the remaining filters, including files the user had
// never seen. That was survivable for a rating and is not survivable for a
// write that stamps a location permanently into a file, which is what made it
// worth fixing (2026-08-25).
//
// The fix is to stop restating the vocabulary. Values are carried untyped and
// handed to filterQuery, the same parser /api/search uses, so a selector means
// exactly what the filter bar showed and a filter added there can never again
// be missing here. Keys filterQuery does not know are ignored, as they are on
// the query string.
type batchQuery map[string]string

// UnmarshalJSON accepts the JSON shapes a filter value plausibly arrives in.
// The dashboard sends every param as a string (its SearchParams are strings),
// but a hand-written client sending min_rating as a number is not wrong, and
// silently rejecting the whole selector over it would be.
func (bq *batchQuery) UnmarshalJSON(b []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(batchQuery, len(raw))
	for k, v := range raw {
		switch t := v.(type) {
		case nil:
			// Absent and null mean the same thing: no filter.
		case string:
			out[k] = t
		case bool:
			out[k] = strconv.FormatBool(t)
		case float64:
			out[k] = strconv.FormatFloat(t, 'f', -1, 64)
		default:
			return fmt.Errorf("filter %q must be a string, number or boolean", k)
		}
	}
	*bq = out
	return nil
}

// toQuery renders the selector through the shared filter parser. Paging,
// sort and access-control scoping are deliberately not part of it — a bulk
// operation applies to the whole match, and the caller scopes it.
func (bq batchQuery) toQuery() (search.Query, error) {
	v := make(url.Values, len(bq))
	for k, s := range bq {
		if s != "" {
			v.Set(k, s)
		}
	}
	return filterQuery(v)
}

// selector identifies the files a bulk operation applies to: either an
// explicit id list or a search query (all matching). Exactly one is set.
type selector struct {
	Ids   []string    `json:"ids"`
	Query *batchQuery `json:"query"`
}

// scopedFilter builds the SQL WHERE clause (and its args) for a
// selector, restricted to libraries the caller may read. On invalid
// input it returns an HTTP status + message (code 0 = ok).
func (s *Server) scopedFilter(ctx context.Context, id identity, sel selector) (string, []any, int, string) {
	if len(sel.Ids) > 0 && sel.Query != nil {
		return "", nil, http.StatusBadRequest, "provide either ids or query, not both"
	}
	readable, err := s.readableLibraries(ctx, id) // nil = admin (no restriction)
	if err != nil {
		return "", nil, http.StatusInternalServerError, "internal error"
	}

	if len(sel.Ids) > 0 {
		clauses := []string{"id IN (" + sqlPlaceholders(len(sel.Ids)) + ")"}
		args := make([]any, 0, len(sel.Ids)+len(readable))
		for _, h := range sel.Ids {
			args = append(args, h)
		}
		if readable != nil {
			clauses = append(clauses, "library IN ("+sqlPlaceholders(len(readable))+")")
			for _, l := range readable {
				args = append(args, l)
			}
		}
		return strings.Join(clauses, " AND "), args, 0, ""
	}
	if sel.Query == nil {
		return "", nil, http.StatusBadRequest, "empty selector"
	}
	q, err := sel.Query.toQuery()
	if err != nil {
		return "", nil, http.StatusBadRequest, err.Error()
	}
	if q.Library != "" {
		if !id.canRead(q.Library) {
			return "", nil, http.StatusForbidden, "no access to this library"
		}
	} else if readable != nil {
		q.Libraries = readable
	}
	where, args, err := search.BuildWhere(q)
	if err != nil {
		return "", nil, http.StatusBadRequest, err.Error()
	}
	return where, args, 0, ""
}

// sqlPlaceholders returns "?,?,...,?" with n placeholders.
func sqlPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// readableLibraries returns the library ids the caller may read, or nil
// for a global admin (meaning "no restriction").
func (s *Server) readableLibraries(ctx context.Context, id identity) ([]string, error) {
	if id.admin {
		return nil, nil
	}
	all, err := s.libraryIDs(ctx)
	if err != nil {
		return nil, err
	}
	return id.libraryIDs(all), nil
}

// editableLibraries returns the ids of libraries a bulk edit can write:
// the type holds an editable kind, the caller has write access, and the
// mount is writable.
func (s *Server) editableLibraries(ctx context.Context, id identity) ([]string, error) {
	libs, err := s.store.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, lib := range libs {
		if ok, _ := s.libEditable(ctx, id, lib.ID); ok {
			out = append(out, lib.ID)
		}
	}
	return out, nil
}

// editableMediaType reports whether a media *kind* supports tag editing
// at all. Every kind does, but by two different mechanisms: video and
// audio through kid3-cli (MP4-container ilst tags, edited in place) and
// photos through exiftool (EXIF/XMP). writeTagsFor picks between them,
// and photoFieldsFrom bounds which fields a photo can round-trip.
func editableMediaType(t config.MediaType) bool {
	return t == config.MediaTypeVideo || t == config.MediaTypeAudio ||
		t == config.MediaTypePhoto
}

// libHasEditableKind reports whether a library type can hold any editable
// kind at all. It is the coarse, library-level gate; individual files are
// then checked per kind.
func libHasEditableKind(t config.MediaType) bool {
	for _, k := range config.KindsFor(t) {
		if editableMediaType(k) {
			return true
		}
	}
	return false
}

// libEditable reports whether a file in the given library can have its
// metadata written, with a reason when it cannot (for skip reporting).
// It does not consider any individual file's kind — callers holding one
// must also check editableMediaType on it.
func (s *Server) libEditable(ctx context.Context, id identity, libID string) (bool, string) {
	lib, err := s.library(ctx, libID)
	if err != nil {
		return false, "unknown library"
	}
	if !libHasEditableKind(lib.Type) {
		return false, "not an editable library type"
	}
	if !id.canWrite(libID) {
		return false, "no write access"
	}
	if !pathWritable(lib.Path) {
		return false, "library is read-only"
	}
	return true, ""
}

// ---- summary ----

type fieldSummary struct {
	Common *string  `json:"common,omitempty"` // shared value when uniform
	Values []string `json:"values,omitempty"` // distinct values when mixed
	Mixed  bool     `json:"mixed"`
}

type ratingSummary struct {
	Common *int `json:"common,omitempty"`
	Mixed  bool `json:"mixed"`
}

type batchSummaryResp struct {
	Count    int64                   `json:"count"`    // whole selection
	Editable int64                   `json:"editable"` // files this caller can write
	Capped   bool                    `json:"capped"`   // selection exceeds maxBatch
	Fields   map[string]fieldSummary `json:"fields"`
	Rating   ratingSummary           `json:"rating"`
	// Kinds counts the selection by media kind, so the UI can offer only
	// the fields that apply: a photos-only selection has no genre/artist
	// to edit, while a mixed one keeps them for its video/audio files.
	Kinds map[string]int64 `json:"kinds"`
}

// handleBatchSummary returns, for a selection, the shared/mixed value of
// each bulk-editable field so the UI can pre-populate the form. One
// aggregation collects the count, the editable count, the distinct
// present values per field, and whether any file lacks it — a field
// absent on some files and present on others is mixed, not uniform,
// even when only one non-null value exists.
func (s *Server) handleBatchSummary(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Selector selector `json:"selector"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	id := caller(r)
	where, args, code, msg := s.scopedFilter(r.Context(), id, req.Selector)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}

	editable, err := s.editableLibraries(r.Context(), id)
	if err != nil {
		s.internalError(w, err)
		return
	}
	row, err := s.store.BatchSummary(r.Context(), where, args, editable)
	if err != nil {
		s.internalError(w, err)
		return
	}

	resp := batchSummaryResp{Fields: map[string]fieldSummary{}}
	resp.Count = row.Count
	resp.Editable = row.Editable
	resp.Capped = row.Count > maxBatch
	resp.Kinds = row.Kinds
	resp.Fields["genre"] = textSummary(row.Genre, row.GenreNull)
	resp.Fields["artist"] = textSummary(row.Artist, row.ArtistNull)
	resp.Fields["album"] = textSummary(row.Album, row.AlbumNull)
	resp.Fields["album_artist"] = textSummary(row.AlbumArtist, row.AlbumArtistNull)
	resp.Fields["comment"] = textSummary(row.Comment, row.CommentNull)
	resp.Fields["date"] = textSummary(row.Date, row.DateNull)
	resp.Rating = summarizeRating(row.Rating, row.RatingNull)
	writeJSON(w, resp)
}

// textSummary reports whether a field is shared across the selection.
// hasNull marks that at least one file lacks the field entirely; an
// absent value counts as its own distinct state, so a field present
// (with one value) on some files and absent on others is mixed, not
// uniform.
func textSummary(vals []string, hasNull bool) fieldSummary {
	if hasNull {
		vals = append(vals, "")
	}
	switch len(vals) {
	case 0:
		empty := ""
		return fieldSummary{Common: &empty}
	case 1:
		return fieldSummary{Common: &vals[0]}
	default:
		sort.Strings(vals)
		if len(vals) > maxDistinct {
			vals = vals[:maxDistinct]
		}
		return fieldSummary{Values: vals, Mixed: true}
	}
}

// summarizeRating is textSummary's rating-specific counterpart (ratings
// are numeric, so "unrated" can't share a slice with the star values).
func summarizeRating(vals []int, hasNull bool) ratingSummary {
	if len(vals) == 0 {
		return ratingSummary{} // uniform: none rated (including hasNull=true)
	}
	if len(vals) == 1 && !hasNull {
		v := vals[0]
		return ratingSummary{Common: &v}
	}
	return ratingSummary{Mixed: true}
}

// ---- apply ----

type batchItem struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type batchResult struct {
	Requested int         `json:"requested"`
	Updated   int         `json:"updated"`
	Skipped   []batchItem `json:"skipped"`
	Failed    []batchItem `json:"failed"`
}

// handleBatchUpdate writes the patch (only the fields present) into every
// file in the selection, then updates the changed fields in the database
// directly (no per-file re-extract — only tags changed). Video and audio
// are written one at a time via kid3-cli; photos are collected and written
// through batched exiftool invocations. Files in a library that is not
// editable, and photos with no applicable field in the patch, are skipped
// with a reason; per-file write failures are reported without aborting the
// rest.
func (s *Server) handleBatchUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Selector selector `json:"selector"`
		Patch    tagPatch `json:"patch"`
		// KeywordMode selects how a keyword edit combines with each file's
		// existing keywords: "add" unions them (never removing what differs
		// between files), "replace" overwrites the whole list. Ignored when
		// the patch carries no keywords; defaults to "replace".
		KeywordMode string `json:"keyword_mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Patch.Rating != nil && (*req.Patch.Rating < 0 || *req.Patch.Rating > 5) {
		jsonError(w, http.StatusBadRequest, "rating must be between 0 and 5")
		return
	}
	kwMode := req.KeywordMode
	if req.Patch.Keywords != nil {
		if kwMode == "" {
			kwMode = "replace"
		}
		if kwMode != "add" && kwMode != "replace" {
			jsonError(w, http.StatusBadRequest, `keyword_mode must be "add" or "replace"`)
			return
		}
	}
	// Dates are validated up front so a malformed one is a bad request
	// rather than a per-file write failure repeated across the selection.
	if err := photoFieldsFrom(req.Patch).Validate(); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	id := caller(r)
	where, args, code, msg := s.scopedFilter(r.Context(), id, req.Selector)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}

	refs, err := s.store.ResolveFiles(r.Context(), where, args, maxBatch+1)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if len(refs) > maxBatch {
		jsonError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("selection too large (over %d files) — narrow the filter", maxBatch))
		return
	}

	// ⚠️ A video location write copies the whole file, so a selection is
	// bounded by bytes as well as by file count. maxBatch alone does not
	// bound it: 2000 films is hours inside one synchronous request, while
	// 2000 phone clips is a couple of minutes — the same count, wildly
	// different cost. Photos never needed this because they are small.
	//
	// Measured on the storage this is actually used against: 0.94 GB in
	// 3.38 s on an exFAT external NVMe (~285 MB/s), and 2.27 s on a local SSD.
	// So 4 GB is roughly 15 s — inside the request timeouts a reverse proxy
	// imposes by default, well above the motivating case (a holiday folder of
	// phone clips), and well below a library-wide selection of films.
	//
	// ⚠️ Treat it as a blast-radius guard rather than a latency guarantee:
	// throughput still depends on the storage, and a slower drive makes the
	// same 4 GB take proportionally longer. If that ever bites, the answer is
	// the async-job treatment POST /api/files/convert already has, not a
	// smaller number here.
	if req.Patch.GPS != nil {
		var bytes int64
		for _, ref := range refs {
			if config.NormalizeType(config.MediaType(ref.Type)) == config.MediaTypeVideo {
				bytes += ref.Size
			}
		}
		if bytes > maxLocationBytes {
			jsonError(w, http.StatusUnprocessableEntity, fmt.Sprintf(
				"this selection holds %.1f GB of video and setting a location rewrites each file "+
					"(limit %.0f GB) — narrow the selection, or set the location on the photos and "+
					"the videos separately",
				float64(bytes)/(1<<30), float64(maxLocationBytes)/(1<<30)))
			return
		}
	}

	// One lookup for the whole batch — see the same note in handleSetDate.
	protect := s.protection(r)

	// A video location is a second write with a second tool (exiftool, not
	// kid3), so it is tracked separately from the kid3 field set.
	locating := req.Patch.GPS != nil
	avFields := tagFieldsFrom(req.Patch)
	// Track lives in the binary trkn atom, read back into the audio
	// subdocument by ffprobe. The bulk path skips the per-file re-extract
	// that would rebuild it, so track stays a single-file edit.
	avFields.Track = nil
	photoFields := photoFieldsFrom(req.Patch)

	// A location cannot be projected into the document the way the scalar
	// tags are: it is stored as a GeoJSON point that only
	// scan.fieldSet.putLocation writes, and internal/search documents that
	// sole-writer property as what makes missing=gps trustworthy. So an edit
	// that touches coordinates re-reads the files it wrote instead, through
	// scan.RefreshPhotos — one exiftool invocation per 48 files, and the
	// point still has exactly one author. See RefreshPhotos for the full
	// reasoning.
	//
	// refresh collects the written photos per library, since a selector may
	// span several and each re-extract needs its library's root path.
	// ⚠️ Video is refreshed separately from photos. RefreshPhotos batches 48
	// files into one exiftool invocation, which is only meaningful for the
	// tool that reads photos; a video is re-read with ffprobe by RefreshFile,
	// one at a time. Both end up re-extracting rather than projecting, which
	// is the property that matters — scan.fieldSet.putLocation stays the sole
	// author of doc.gps, and missing=gps stays trustworthy.
	refreshing := req.Patch.GPS != nil
	refresh := map[string][]string{}
	refreshAV := map[string][]string{}
	pathByID := map[string]string{}

	// Resolve each file's target keyword list. In "replace" mode it is the
	// same supplied list for every file; in "add" mode it unions the supplied
	// keywords with what each file already carries, so the write differs per
	// file. targetKeywords returns nil when the edit does not touch keywords.
	var supplied []string
	var currentKeywords map[string][]string
	perFileKeywords := req.Patch.Keywords != nil && kwMode == "add"
	if req.Patch.Keywords != nil {
		supplied = keywords.Normalize(*req.Patch.Keywords)
		if perFileKeywords {
			ids := make([]string, len(refs))
			for i, ref := range refs {
				ids[i] = ref.ID
			}
			currentKeywords, err = s.store.KeywordsFor(r.Context(), ids)
			if err != nil {
				s.internalError(w, err)
				return
			}
		}
	}
	targetKeywords := func(fileID string) *[]string {
		if req.Patch.Keywords == nil {
			return nil
		}
		if kwMode == "replace" {
			list := supplied
			return &list
		}
		merged := keywords.Normalize(append(append([]string{}, currentKeywords[fileID]...), supplied...))
		return &merged
	}

	resp := batchResult{Requested: len(refs), Skipped: []batchItem{}, Failed: []batchItem{}}
	var patches []db.Patch

	// record queues the database patch for a file whose write succeeded.
	// effective is the patch narrowed to the fields that kind actually
	// stores, so a mixed selection cannot write a video-only field into a
	// photo's document (nothing would ever clear it: a photo re-extract
	// neither sets nor unsets those keys).
	record := func(id, abs string, effective tagPatch, kw *[]string) {
		set, unset := updateFromPatch(effective)
		// Keywords are resolved per file (add mode unions with existing), so
		// they are threaded in here rather than through updateFromPatch.
		if kw != nil {
			if len(*kw) > 0 {
				set["keywords"] = *kw
			} else {
				unset = append(unset, "keywords")
			}
		}
		// Re-stat and re-stamp the extraction witness so the next scan sees
		// the file as unchanged. Both halves must be written: PendingFiles
		// treats a missing meta_size as "needs extraction", so stamping only
		// meta_mtime would leave every bulk-edited file permanently pending.
		if st, err := os.Stat(abs); err == nil {
			set["mtime"] = st.ModTime().Unix()
			set["size"] = st.Size()
			set["meta_mtime"] = st.ModTime().Unix()
			set["meta_size"] = st.Size()
		}
		// The write rewrote the file, so its stored content signature no
		// longer describes the bytes on disk. Refresh it, or a later move
		// of this file would go unrecognized and cost it its record id.
		if sig, err := scan.ContentSignature(abs); err == nil {
			set["csig"] = sig
		}
		if len(set) > 0 || len(unset) > 0 {
			// Scalar tag edit only: keep the technical subdocuments as-is.
			patches = append(patches, db.Patch{ID: id, Set: set, Unset: unset})
		}
		resp.Updated++
	}

	// written is called once per file whose write succeeded. It chooses how
	// that file's record catches up: the cheap projection above, or a
	// re-extract when the edit touched coordinates. Every call site goes
	// through here so the choice is made in one place rather than at each of
	// the three write branches.
	written := func(kind config.MediaType, id, library, rel, abs string, effective tagPatch, kw *[]string) {
		if refreshing {
			pathByID[id] = rel
			if kind == config.MediaTypePhoto {
				refresh[library] = append(refresh[library], id)
			} else {
				refreshAV[library] = append(refreshAV[library], id)
			}
			resp.Updated++
			return
		}
		record(id, abs, effective, kw)
	}

	// Photos are written in batched exiftool invocations rather than one
	// process per file, so they are collected here and written below.
	type photoTarget struct{ id, rel, abs, library string }
	var photos []photoTarget

	for _, ref := range refs {
		if ok, reason := s.libEditable(r.Context(), id, ref.Library); !ok {
			resp.Skipped = append(resp.Skipped, batchItem{Path: ref.Path, Reason: reason})
			continue
		}
		kind := config.NormalizeType(config.MediaType(ref.Type))
		if !editableMediaType(kind) {
			resp.Skipped = append(resp.Skipped, batchItem{Path: ref.Path, Reason: "not an editable media type"})
			continue
		}
		if ok, msg := writerAvailable(kind, locating && kind == config.MediaTypeVideo); !ok {
			resp.Skipped = append(resp.Skipped, batchItem{Path: ref.Path, Reason: msg})
			continue
		}
		lib, _ := s.library(r.Context(), ref.Library)
		abs := filepath.Join(lib.Path, filepath.FromSlash(ref.Path))

		if kind == config.MediaTypePhoto {
			// A mixed selection may be edited on a field photos cannot
			// store (genre, artist, …). Those are dropped rather than
			// rejected — the video and audio files in the same selection
			// are still edited — so say so instead of counting a photo as
			// updated when nothing was written to it. Keywords count as an
			// applicable field (photos store them).
			if photoFields.Empty() {
				resp.Skipped = append(resp.Skipped, batchItem{
					Path:   ref.Path,
					Reason: "nothing in this edit applies to a photo (photos store description, date, rating and keywords)"})
				continue
			}
			if perFileKeywords {
				// "Add" keywords differ per file, so this photo cannot ride
				// the shared batched exiftool write — write it on its own.
				pf := photoFields
				pf.Keywords = targetKeywords(ref.ID)
				if err := photowrite.Write(abs, pf); err != nil {
					resp.Failed = append(resp.Failed, batchItem{Path: ref.Path, Reason: err.Error()})
					continue
				}
				written(kind, ref.ID, ref.Library, ref.Path, abs, photoTagPatch(req.Patch), targetKeywords(ref.ID))
				continue
			}
			photos = append(photos, photoTarget{id: ref.ID, rel: ref.Path, abs: abs, library: ref.Library})
			continue
		}
		// The mirror of the photo check above: a patch with nothing this kind
		// can store is reported as skipped rather than counted as updated.
		// ⚠️ A location now counts as applicable for video — it did not
		// before 2026-08-27 — but still not for audio, where a capture
		// location is not a fact about anything.
		writesLocation := locating && kind == config.MediaTypeVideo
		if avFields.Empty() && req.Patch.Keywords == nil && !writesLocation {
			reason := "nothing in this edit applies to a video or audio file"
			if locating && kind == config.MediaTypeAudio {
				reason = "nothing in this edit applies to an audio file (a location can only be written to a photo or a video)"
			}
			resp.Skipped = append(resp.Skipped, batchItem{Path: ref.Path, Reason: reason})
			continue
		}
		// Video/audio: keywords may be per-file (add mode), so set them on a
		// per-file copy of the shared field set.
		f := avFields
		f.Keywords = targetKeywords(ref.ID)
		if !f.Empty() || req.Patch.Keywords != nil {
			if err := s.timeTagWrite(ref.Library, func() (tagwrite.Route, error) {
				return tagwriter.WriteNormalizing(abs, f, protect)
			}); err != nil {
				resp.Failed = append(resp.Failed, batchItem{Path: ref.Path, Reason: err.Error()})
				continue
			}
		}
		if writesLocation {
			// Last, so the write this edit exists for is the one that lands.
			// A container that cannot hold the atoms (AVI, MKV) fails here
			// with exiftool's own message, which names the container.
			if err := photowrite.WriteLocation(abs, *req.Patch.GPS); err != nil {
				resp.Failed = append(resp.Failed, batchItem{Path: ref.Path, Reason: err.Error()})
				continue
			}
		}
		written(kind, ref.ID, ref.Library, ref.Path, abs, req.Patch, targetKeywords(ref.ID))
	}

	if len(photos) > 0 {
		paths := make([]string, len(photos))
		for i, p := range photos {
			paths[i] = p.abs
		}
		failed, err := photowrite.WriteBatch(paths, photoFields)
		if err != nil {
			// Only a problem with the patch itself, already validated above.
			s.internalError(w, err)
			return
		}
		for _, p := range photos {
			if reason, bad := failed[p.abs]; bad {
				resp.Failed = append(resp.Failed, batchItem{Path: p.rel, Reason: reason})
				continue
			}
			// This branch only runs for replace/no-keyword edits (add mode
			// writes photos per file above), so the target list is uniform.
			written(config.MediaTypePhoto, p.id, p.library, p.rel, p.abs, photoTagPatch(req.Patch), targetKeywords(p.id))
		}
	}

	// Re-extract the files whose location changed. This runs after every
	// write, so one exiftool invocation covers up to 48 files rather than one
	// per edit, and it reads back exactly what was written.
	for library, ids := range refresh {
		lib, err := s.library(r.Context(), library)
		if err != nil {
			s.internalError(w, err)
			return
		}
		stale, err := scan.RefreshPhotos(r.Context(), s.store, *lib, ids)
		if err != nil {
			s.internalError(w, err)
			return
		}
		// The file on disk is correct; only its record is not. That is a
		// failure the user has to know about — the coordinates they set will
		// not be searchable until the next scan reaches the file — but it is
		// not the same as the write failing, so it says which happened.
		for id, rerr := range stale {
			resp.Updated--
			resp.Failed = append(resp.Failed, batchItem{
				Path:   pathByID[id],
				Reason: "location written to the file, but re-reading it failed: " + rerr.Error(),
			})
		}
	}

	// Video is re-read one file at a time: RefreshFile runs ffprobe, which has
	// no batched form the way the photo reader does.
	for library, ids := range refreshAV {
		lib, err := s.library(r.Context(), library)
		if err != nil {
			s.internalError(w, err)
			return
		}
		for _, id := range ids {
			if _, _, rerr := scan.RefreshFile(r.Context(), s.store, *lib, id); rerr != nil {
				resp.Updated--
				resp.Failed = append(resp.Failed, batchItem{
					Path:   pathByID[id],
					Reason: "location written to the file, but re-reading it failed: " + rerr.Error(),
				})
			}
		}
	}

	if err := s.store.ApplyPatches(r.Context(), patches); err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, resp)
}

// photoTagPatch narrows a patch to the fields a photo stores. The bulk
// path writes the database directly from the request instead of
// re-extracting, so without this a mixed selection would leave e.g. a
// genre on a photo's document that no rescan would ever remove.
func photoTagPatch(p tagPatch) tagPatch {
	return tagPatch{Title: p.Title, Comment: p.Comment, Date: p.Date, Rating: p.Rating}
}

// updateFromPatch builds the changed-field set/unset for the tag fields
// only (mtime/size/meta_mtime are added by the caller from a fresh
// stat). An empty string clears (unsets) a field; rating 0 clears it.
func updateFromPatch(p tagPatch) (map[string]any, []string) {
	set := map[string]any{}
	var unset []string
	put := func(field string, v *string) {
		if v == nil {
			return
		}
		if *v == "" {
			unset = append(unset, field)
		} else {
			set[field] = *v
		}
	}
	put("title", p.Title)
	put("artist", p.Artist)
	put("album", p.Album)
	put("album_artist", p.AlbumArtist)
	put("genre", p.Genre)
	put("comment", p.Comment)
	put("date", p.Date)
	// Track is intentionally omitted: it is a bulk non-field and lives in
	// the audio subdocument (rebuilt by a full re-extract), not top-level.
	if p.Rating != nil {
		if *p.Rating <= 0 {
			unset = append(unset, "rating")
		} else {
			set["rating"] = *p.Rating
		}
	}
	return set, unset
}
