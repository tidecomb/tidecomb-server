package artlookup

import (
	"context"
	"testing"
)

type titleOnly struct{ confidentAlbum bool }

func (titleOnly) Name() string { return SourceITunes }
func (s titleOnly) Album(context.Context, string, string) ([]Candidate, error) {
	if s.confidentAlbum {
		return []Candidate{{Source: SourceITunes, ID: "1", Album: "Tagged", Score: ScoreExact}}, nil
	}
	return nil, nil
}
func (titleOnly) Song(context.Context, string, string) ([]Candidate, error) {
	return []Candidate{{Source: SourceITunes, ID: "2", Album: "Real", Score: ScoreSingle}}, nil
}
func (titleOnly) ByID(context.Context, string) (*Candidate, error) { return nil, nil }

// TestGroupTriesTheTitle: an album nothing matches is searched by title, and
// that match is offered, never applied without asking.
func TestGroupTriesTheTitle(t *testing.T) {
	q := Query{Artist: "A", Album: "Wrong Album", Title: "Song"}
	res, err := (&Lookup{Sources: []Source{titleOnly{}}}).Group(context.Background(), q)
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].ID != "2" {
		t.Fatalf("%+v %v", res, err)
	}
	for _, tier := range Tiers {
		if res.Pick(tier) != nil {
			t.Errorf("tier %s applies a title match for an album group", tier)
		}
	}
	res, err = (&Lookup{Sources: []Source{titleOnly{confidentAlbum: true}}}).Group(context.Background(), q)
	if err != nil || len(res.Candidates) != 1 || res.Pick(TierExact) == nil {
		t.Errorf("a confident album asks no title and applies: %+v %v", res, err)
	}
}
