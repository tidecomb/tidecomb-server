package server

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// The grid ladder, which is pure arithmetic and worth pinning separately from
// anything that needs a store.
func TestSnapGrid(t *testing.T) {
	if got := snapGrid(180); got != 180 {
		t.Errorf("snapGrid(180) = %v", got)
	}
	// Snaps down to the ladder, never to the value asked for: boundaries have
	// to stay on the ±180 anchors that keep a cell off the antimeridian.
	if got := snapGrid(1); got != 180/math.Pow(2, 7) {
		t.Errorf("snapGrid(1) = %v, want %v", got, 180/math.Pow(2, 7))
	}
	if got := snapGrid(1e-9); got != 180/math.Pow(2, gridSteps) {
		t.Errorf("snapGrid of something tiny = %v, want the finest step", got)
	}
}

// Worst case, deliberately conservative: a coarser map than strictly needed is
// a far better failure than one that blows the bound it exists to keep.
func TestChooseGridFitsTheCap(t *testing.T) {
	for _, c := range []struct{ latSpan, lonSpan float64 }{
		{170, 340}, {10, 10}, {0.5, 0.5}, {126.51, 89},
	} {
		g := chooseGrid(c.latSpan, c.lonSpan, maxPoints)
		worst := math.Ceil(c.latSpan/g) * math.Ceil(c.lonSpan/g)
		if worst > maxPoints {
			t.Errorf("span %vx%v chose %v — worst case %v cells exceeds %d",
				c.latSpan, c.lonSpan, g, worst, maxPoints)
		}
	}
}

// Every match at one spot has no extent. Dividing by it must not produce a
// NaN grid, which would make every cell key null and collapse the response.
func TestChooseGridSurvivesADegenerateExtent(t *testing.T) {
	g := chooseGrid(0, 0, maxPoints)
	if g <= 0 || math.IsNaN(g) {
		t.Errorf("chooseGrid of nothing = %v", g)
	}
}

func TestParseGrid(t *testing.T) {
	if g, err := parseGrid(""); err != nil || g != 0 {
		t.Errorf("empty = %v, %v; want 0 meaning 'let the server decide'", g, err)
	}
	for _, bad := range []string{"nope", "0", "-1", "181", "NaN"} {
		if _, err := parseGrid(bad); err == nil {
			t.Errorf("parseGrid(%q) must be rejected", bad)
		}
	}
	if g, _ := parseGrid("45"); g != 45 {
		t.Errorf("parseGrid(45) = %v", g)
	}
}

// End to end: an explicit grid groups the response and reports what it did.
func TestPointsAggregateOnRequest(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	if err := s.CreateLibrary(ctx, &config.Library{
		ID: "pics", Name: "Pics", Path: t.TempDir(), Type: config.MediaTypePhoto}); err != nil {
		t.Fatal(err)
	}
	pt := func(lon, lat float64) *db.GeoPoint {
		return &db.GeoPoint{Type: "Point", Coordinates: []float64{lon, lat}}
	}
	for _, f := range []db.File{
		{ID: db.NewID(), Library: "pics", Path: "ca1.jpg", Type: "photo", GPS: pt(-124.11, 41.03), Mtime: 1, LastSeen: 1},
		{ID: db.NewID(), Library: "pics", Path: "ca2.jpg", Type: "photo", GPS: pt(-124.16, 41.07), Mtime: 1, LastSeen: 1},
		{ID: db.NewID(), Library: "pics", Path: "paris.jpg", Type: "photo", GPS: pt(2.35, 48.85), Mtime: 1, LastSeen: 1},
	} {
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })

	get := func(t *testing.T, query string) pointsResponse {
		t.Helper()
		w := request(t, h, "GET", "/api/libraries/pics/points"+query, "secret")
		if w.Code != http.StatusOK {
			t.Fatalf("points%s: %d %s", query, w.Code, w.Body)
		}
		var resp pointsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Under the cap and unasked, the response is exact: one entry per file,
	// each naming its file, and no grid reported.
	exact := get(t, "")
	if len(exact.Points) != 3 || exact.Total != 3 || exact.Grid != 0 {
		t.Fatalf("exact: %d points, total %d, grid %v", len(exact.Points), exact.Total, exact.Grid)
	}
	for _, p := range exact.Points {
		if p.ID == "" {
			t.Error("an exact point must still name its file")
		}
		if p.Count != 0 {
			t.Errorf("count = %d; exact points omit it entirely rather than repeating 1", p.Count)
		}
	}

	// Asked for a coarse grid, the two California photos become one entry
	// carrying their count and naming neither.
	grouped := get(t, "?grid=45")
	if len(grouped.Points) != 2 {
		t.Fatalf("grouped: %d points, want 2: %+v", len(grouped.Points), grouped.Points)
	}
	if grouped.Total != 3 {
		t.Errorf("total = %d, want 3 — files covered, not entries", grouped.Total)
	}
	if grouped.Grid != 45 {
		t.Errorf("grid = %v, want it reported back as 45", grouped.Grid)
	}
	var found bool
	for _, p := range grouped.Points {
		if p.Count == 2 {
			found = true
			if p.ID != "" {
				t.Error("an aggregated entry must not name one of its files")
			}
		}
	}
	if !found {
		t.Errorf("no entry carried the pair: %+v", grouped.Points)
	}

	// A malformed grid is a 400, not a silently ignored parameter.
	if w := request(t, h, "GET", "/api/libraries/pics/points?grid=nope", "secret"); w.Code != http.StatusBadRequest {
		t.Errorf("grid=nope: got %d, want 400", w.Code)
	}

	// And the filters still apply, aggregated or not.
	filtered := get(t, "?grid=45&path=paris")
	if filtered.Total != 1 {
		t.Errorf("filtered total = %d, want 1", filtered.Total)
	}
}
