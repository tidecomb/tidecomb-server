package db

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"path/filepath"
	"testing"
)

func pt(lon, lat float64) *GeoPoint {
	return &GeoPoint{Type: "Point", Coordinates: []float64{lon, lat}}
}

// The three California points sit within ~0.06° of each other, so a coarse
// grid folds them into one cell and a fine one keeps them apart. Paris is far
// enough away to be its own cell at any resolution.
func geoSeed(t *testing.T) *Store {
	t.Helper()
	s := openTest(t)
	seed(t, s, []File{
		{Library: "pics", Path: "ca1.jpg", Type: "photo", GPS: pt(-124.11, 41.03)},
		{Library: "pics", Path: "ca2.jpg", Type: "photo", GPS: pt(-124.16, 41.07)},
		{Library: "pics", Path: "ca3.jpg", Type: "photo", GPS: pt(-124.12, 41.05)},
		{Library: "pics", Path: "paris.jpg", Type: "photo", GPS: pt(2.35, 48.85)},
		{Library: "pics", Path: "notag.jpg", Type: "photo"},
	})
	return s
}

const hasGeo = "gps_lat IS NOT NULL"

func TestGeoPointExtent(t *testing.T) {
	s := geoSeed(t)
	e, err := s.GeoPointExtent(context.Background(), hasGeo, nil)
	if err != nil {
		t.Fatal(err)
	}
	if e.Count != 4 {
		t.Errorf("count = %d, want 4 (the un-geotagged file is not in it)", e.Count)
	}
	if e.MinLon.Float64 != -124.16 || e.MaxLon.Float64 != 2.35 {
		t.Errorf("lon extent = %v..%v", e.MinLon.Float64, e.MaxLon.Float64)
	}
	if got := e.LonSpan(); math.Abs(got-126.51) > 1e-9 {
		t.Errorf("LonSpan = %v, want 126.51", got)
	}
}

// An empty match must report no extent rather than 0,0 — which is a real
// place in the Gulf of Guinea, and would frame every empty map on it.
func TestGeoPointExtentOfNothingIsNull(t *testing.T) {
	s := geoSeed(t)
	e, err := s.GeoPointExtent(context.Background(), "library = ?", []any{"nope"})
	if err != nil {
		t.Fatal(err)
	}
	if e.Count != 0 {
		t.Fatalf("count = %d, want 0", e.Count)
	}
	if e.MinLat.Valid || e.LatSpan() != 0 {
		t.Errorf("an empty extent must not claim a position: %+v", e)
	}
}

func TestGeoCellsGroupsNearbyAndSeparatesDistant(t *testing.T) {
	s := geoSeed(t)
	ctx := context.Background()

	// One degree: the three California photos share a cell, Paris does not.
	cells, total, err := s.GeoCells(ctx, hasGeo, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(cells) != 2 {
		t.Fatalf("cells = %d, want 2: %+v", len(cells), cells)
	}
	if total != 4 {
		t.Errorf("total = %d, want 4 — the files covered, not the cells", total)
	}
	var grouped, single MapPoint
	for _, c := range cells {
		if c.Count > 1 {
			grouped = c
		} else {
			single = c
		}
	}
	if grouped.Count != 3 {
		t.Errorf("the California cell holds %d, want 3", grouped.Count)
	}
	// The centroid, not the cell centre: the mean of the three, which is
	// nowhere near the corner a lattice would snap to.
	if math.Abs(grouped.Lat-41.05) > 1e-9 || math.Abs(grouped.Lon-(-124.13)) > 1e-9 {
		t.Errorf("centroid = %v,%v want 41.05,-124.13", grouped.Lat, grouped.Lon)
	}
	// A cell holding exactly one file names it; an aggregate cannot.
	if single.ID == "" {
		t.Error("a single-file cell must carry its file id")
	}
	if grouped.ID != "" {
		t.Error("an aggregated cell must not name any one of its files")
	}
}

// Finer than the cluster's own spread splits it, which is what makes the map
// resolve as you zoom.
func TestAFineGridSeparatesTheCluster(t *testing.T) {
	s := geoSeed(t)
	cells, _, err := s.GeoCells(context.Background(), hasGeo, nil, 180/math.Pow(2, 13))
	if err != nil {
		t.Fatal(err)
	}
	if len(cells) != 4 {
		t.Errorf("cells = %d, want 4 — every file its own", len(cells))
	}
}

// ⚠️ The grid is anchored by shifting into positive space before truncating.
// `cast(x AS INTEGER)` truncates toward zero, so without the shift the two
// cells either side of the equator and the prime meridian fold into one — and
// a photo just north of the equator would plot with one just south of it.
func TestCellsDoNotFoldAcrossZero(t *testing.T) {
	s := openTest(t)
	seed(t, s, []File{
		{Library: "pics", Path: "north.jpg", Type: "photo", GPS: pt(10, 10)},
		{Library: "pics", Path: "south.jpg", Type: "photo", GPS: pt(10, -10)},
		{Library: "pics", Path: "west.jpg", Type: "photo", GPS: pt(-10, 10)},
	})
	cells, _, err := s.GeoCells(context.Background(), hasGeo, nil, 45)
	if err != nil {
		t.Fatal(err)
	}
	if len(cells) != 3 {
		t.Errorf("cells = %d, want 3 — truncation folded a hemisphere", len(cells))
	}
}

// The dots answer for the caller's filters, aggregated or not — the rule that
// stops a box being drawn over dots that cannot match.
func TestGeoCellsHonourTheWhereClause(t *testing.T) {
	s := geoSeed(t)
	cells, total, err := s.GeoCells(context.Background(),
		hasGeo+" AND path = ?", []any{"paris.jpg"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(cells) != 1 || total != 1 {
		t.Fatalf("cells=%d total=%d, want 1 and 1", len(cells), total)
	}
}

func TestGeoCellsRejectsANonPositiveGrid(t *testing.T) {
	s := geoSeed(t)
	if _, _, err := s.GeoCells(context.Background(), hasGeo, nil, 0); err == nil {
		t.Error("a zero grid must be an error, not an infinite loop or a divide")
	}
}

// The repo's first benchmark.
//
// Every performance claim here has been a field report, which is why the GPS
// cost sat unfixed for three weeks behind "defer until measured" — nobody
// could measure. This is what lets the escalation trigger in the tracker
// (aggregation over ~1s moves to an R-tree) ever actually fire.
//
//	go test ./internal/db/ -run xxx -bench GeoCells -benchtime 1x
func BenchmarkGeoCells(b *testing.B) {
	for _, n := range []int{100_000, 1_000_000} {
		b.Run(fmt.Sprintf("files=%d", n), func(b *testing.B) {
			s := benchStore(b, n)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				cells, _, err := s.GeoCells(context.Background(), hasGeo, nil, 180/math.Pow(2, 8))
				if err != nil {
					b.Fatal(err)
				}
				if len(cells) == 0 {
					b.Fatal("no cells")
				}
			}
		})
	}
}

func BenchmarkGeoBBox(b *testing.B) {
	s := benchStore(b, 1_000_000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.GeoPointExtent(context.Background(),
			hasGeo+" AND gps_lon BETWEEN ? AND ? AND gps_lat BETWEEN ? AND ?",
			[]any{-125.0, -120.0, 35.0, 42.0}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkMissingGPS measures the query the geo-fill feature is discovered
// through: "which files still have no location?".
//
// It is the complement of the bounding box, and it cannot use the same index.
// idx_files_gps is partial — WHERE gps_lat IS NOT NULL — and SQLite may only
// use a partial index when the query's own WHERE implies that predicate. A
// query asking for IS NULL implies the opposite, so this is a scan, and
// because gps_lat is a VIRTUAL generated column the scan evaluates a
// json_extract per row. Promoting the columns fixed the has-GPS direction
// only; this is the direction it did not fix.
//
// Half the corpus is un-geotagged, which is roughly what a library looks like
// before the feature has been used and is the worst case for the scan.
func BenchmarkMissingGPS(b *testing.B) {
	for _, n := range []int{100_000, 1_000_000} {
		b.Run(fmt.Sprintf("files=%d", n), func(b *testing.B) {
			s := benchStoreMix(b, n, 0.5)
			// The index now ships (schema.go, lateDerivedIndexSQL), so this
			// benchmark drops it to keep measuring the *cost it removes*.
			// Without that the pair below would report the same number twice
			// and the reason the index exists would stop being visible.
			if _, err := s.db.ExecContext(context.Background(),
				"DROP INDEX IF EXISTS idx_files_no_gps"); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var count int64
				err := s.db.QueryRowContext(context.Background(),
					"SELECT COUNT(*) FROM files WHERE library = ? AND gps_lat IS NULL",
					"pics").Scan(&count)
				if err != nil {
					b.Fatal(err)
				}
				if count == 0 {
					b.Fatal("no rows")
				}
			}
		})
	}
}

// BenchmarkMissingGPSIndexed is the same query as it actually runs, against
// the shipped schema's idx_files_no_gps. The pair is the measurement that
// justified adding it: 63.3 ms -> 3.8 ms at 100k, 657 ms -> 38.8 ms at 1M.
func BenchmarkMissingGPSIndexed(b *testing.B) {
	for _, n := range []int{100_000, 1_000_000} {
		b.Run(fmt.Sprintf("files=%d", n), func(b *testing.B) {
			s := benchStoreMix(b, n, 0.5)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var count int64
				err := s.db.QueryRowContext(context.Background(),
					"SELECT COUNT(*) FROM files WHERE library = ? AND gps_lat IS NULL",
					"pics").Scan(&count)
				if err != nil {
					b.Fatal(err)
				}
				if count == 0 {
					b.Fatal("no rows")
				}
			}
		})
	}
}

// benchStore seeds n geotagged files in clusters, because a personal library
// is not uniformly scattered — photos pile up around a few homes and trips,
// and a uniform spread would flatter the grouping by producing far more
// occupied cells than reality does.
func benchStore(b *testing.B, n int) *Store { return benchStoreMix(b, n, 0) }

// benchStoreMix is benchStore with a share of the files carrying no
// coordinates at all, for the queries that are about their absence.
func benchStoreMix(b *testing.B, n int, missingFrac float64) *Store {
	b.Helper()
	s, err := Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })

	ctx := context.Background()
	rng := rand.New(rand.NewPCG(1, 2))
	centres := make([][2]float64, 40)
	for i := range centres {
		centres[i] = [2]float64{rng.Float64()*340 - 170, rng.Float64()*140 - 70}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO files(id, doc) VALUES(?, ?)")
	if err != nil {
		b.Fatal(err)
	}
	missingEvery := 0
	if missingFrac > 0 {
		missingEvery = int(1 / missingFrac)
	}
	for i := 0; i < n; i++ {
		var doc string
		if missingEvery > 0 && i%missingEvery == 0 {
			doc = fmt.Sprintf(
				`{"library":"pics","path":"p%d.jpg","type":"photo"}`, i)
		} else {
			c := centres[i%len(centres)]
			lon := c[0] + rng.NormFloat64()*0.5
			lat := c[1] + rng.NormFloat64()*0.5
			doc = fmt.Sprintf(
				`{"library":"pics","path":"p%d.jpg","type":"photo","gps":{"type":"Point","coordinates":[%f,%f]}}`,
				i, lon, lat)
		}
		if _, err := stmt.ExecContext(ctx, NewID(), doc); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return s
}
