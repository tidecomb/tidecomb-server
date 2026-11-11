package server

import (
	"errors"
	"math"
	"net/http"
	"strconv"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/search"
)

// pointsResponse carries the coordinates of the geotagged files matching
// the caller's filters, for plotting the map-search dots. The caller frames
// a region and searches it via the bbox filter.
//
// **A point is not always a file.** Above maxPoints the server groups
// coordinates onto a grid and each entry carries the count it stands for, so
// the response stays proportional to grid resolution rather than to library
// size. Total is therefore the number a "N geotagged" label must use —
// len(Points) is a cell count the moment Grid is set, and reading it as a file
// count under-reports silently.
type pointsResponse struct {
	Points []db.MapPoint `json:"points"`
	// Files represented, aggregated or not.
	Total int64 `json:"total"`
	// The cell size in degrees actually used, absent when the points are
	// exact. Reported so a client never has to infer which it got.
	Grid float64 `json:"grid,omitempty"`
}

// maxPoints bounds the map's dot set the way defaultPageSize bounds a search:
// a library of millions of geotagged files must not return one row each.
//
// Above it the server groups rather than truncating, because a truncated map
// is a wrong map — it would silently hide whole regions, and the one thing a
// map has to be is complete about where things are. 25,000 is generous enough
// that a 70k-file library's ~21,000 geotagged files still plot exactly.
const maxPoints = 25000

// gridSteps bounds the ladder of cell sizes, 180/2^n degrees. At n=20 a cell
// is about 19 metres, finer than consumer GPS resolves.
const gridSteps = 20

// parseGrid reads an explicit ?grid= cell size, snapped to the ladder.
//
// Snapping rather than honouring the exact value keeps cell boundaries on the
// ±180 anchors that stop a cell straddling the antimeridian, and means two
// clients asking for "about a degree" get identical, comparable answers.
func parseGrid(raw string) (float64, error) {
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errors.New("grid must be a number of degrees")
	}
	if v <= 0 || v > 180 {
		return 0, errors.New("grid must be greater than 0 and at most 180 degrees")
	}
	return snapGrid(v), nil
}

// snapGrid returns the coarsest ladder cell no larger than v.
func snapGrid(v float64) float64 {
	g := 180.0
	for n := 1; n <= gridSteps; n++ {
		next := 180 / math.Pow(2, float64(n))
		if next < v {
			break
		}
		g = next
	}
	return g
}

// chooseGrid picks the finest ladder cell whose worst case still fits the cap.
//
// Worst case, deliberately: (latSpan/g)*(lonSpan/g) assumes every cell in the
// bounding box is occupied, which no real library manages — photos cluster
// hard around homes and trips. Being conservative means the response is
// smaller than the cap rather than occasionally over it, and a map that is a
// little coarser than it could be is a far better failure than one that blows
// the bound it exists to keep.
func chooseGrid(latSpan, lonSpan float64, cap int) float64 {
	if cap <= 0 {
		return 180
	}
	area := latSpan * lonSpan
	if area <= 0 || math.IsNaN(area) {
		// Every match at one spot, or a degenerate extent: one cell will do,
		// and the finest grid gives the truest position.
		return 180 / math.Pow(2, gridSteps)
	}
	need := math.Sqrt(area / float64(cap))
	return snapGrid(need)
}

// handlePoints returns the coordinates of the geotagged files in a
// library that match the same filter params as /api/search — so a map
// opened after a date filter plots that trip, not the whole library.
// Derived from the index, so it works for offline libraries too. Read
// access required.
//
// Bounded rather than paginated: see writePoints. Paging would not have
// helped, because a map needs the whole set to frame itself and to read
// density — N requests for the same bytes bound nothing.
//
// Two params are deliberately not honored. `bbox` is accepted and
// ignored: scoping the dots to the area already drawn would collapse the
// map into that box, leaving no way to see — or move to — anywhere else.
// `library` is overridden by the path id, which is what the read-access
// check above is made against.
func (s *Server) handlePoints(w http.ResponseWriter, r *http.Request) {
	libID := r.PathValue("id")
	if _, err := s.library(r.Context(), libID); err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if !caller(r).canRead(libID) {
		jsonError(w, http.StatusForbidden, "no access to this library")
		return
	}
	q, err := filterQuery(r.URL.Query())
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	q.Library = libID
	q.Libraries = nil
	// Scope is cleared for the same reason Libraries is: this endpoint's
	// library travels in the path and is authoritative, so a `libraries=`
	// param riding along on the shared filter must not narrow the dots.
	q.Scope = nil
	q.HasGPS = true
	q.BBox = nil
	where, args, err := search.BuildWhere(q)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writePoints(w, r, where, args)
}

// handleGlobalPoints is handlePoints for a scope wider than one library:
// every library the caller can read, or the subset named by ?libraries=.
//
// It exists because the map filter is offered at the cross-library scope
// too, and the dots have to answer for the same result set the list does.
// The per-library route stays: its path id is what its read-access check
// is made against, and the tree navigation that opens it always has one.
//
// `bbox` is accepted and ignored here for the same reason as there —
// scoping the dots to the area already drawn would collapse the map into
// that box, leaving no way to see or move anywhere else.
func (s *Server) handleGlobalPoints(w http.ResponseWriter, r *http.Request) {
	q, err := filterQuery(r.URL.Query())
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	id := caller(r)
	if lib := q.Library; lib != "" && !id.canRead(lib) {
		jsonError(w, http.StatusForbidden, "no access to this library")
		return
	}
	libs, err := s.readableLibraries(r.Context(), id)
	if err != nil {
		s.internalError(w, err)
		return
	}
	// An empty readable set is not "unrestricted": BuildWhere emits no
	// predicate for an empty slice, so a caller with access to nothing
	// would otherwise be handed every geotagged file in the index.
	if !id.admin && len(libs) == 0 {
		writeJSON(w, pointsResponse{Points: []db.MapPoint{}})
		return
	}
	q.Libraries = libs
	q.HasGPS = true
	q.BBox = nil
	where, args, err := search.BuildWhere(q)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writePoints(w, r, where, args)
}

// writePoints answers with exact coordinates when there are few enough, and
// with grid cells when there are not.
//
// The count comes first, from one index-served pass, because the decision
// needs it and because it is also the Total the response carries either way.
// An explicit ?grid= overrides the threshold in both directions: a client that
// wants cells can have them below the cap, and one that wants finer cells than
// the server would pick can ask.
func (s *Server) writePoints(w http.ResponseWriter, r *http.Request, where string, args []any) {
	ctx := r.Context()
	grid, err := parseGrid(r.URL.Query().Get("grid"))
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}

	extent, err := s.store.GeoPointExtent(ctx, where, args)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if extent.Count == 0 {
		writeJSON(w, pointsResponse{Points: []db.MapPoint{}})
		return
	}
	if grid == 0 && extent.Count > maxPoints {
		grid = chooseGrid(extent.LatSpan(), extent.LonSpan(), maxPoints)
	}

	if grid == 0 {
		points, err := s.store.GeoPoints(ctx, where, args)
		if err != nil {
			s.internalError(w, err)
			return
		}
		if points == nil {
			points = []db.MapPoint{}
		}
		writeJSON(w, pointsResponse{Points: points, Total: extent.Count})
		return
	}

	cells, total, err := s.store.GeoCells(ctx, where, args, grid)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if cells == nil {
		cells = []db.MapPoint{}
	}
	writeJSON(w, pointsResponse{Points: cells, Total: total, Grid: grid})
}
