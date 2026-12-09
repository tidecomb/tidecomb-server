package artlookup

import "fmt"

// Tier is an auto-apply choice: which best candidate a lookup may apply
// without anyone choosing it (TC-0228, Revision §2). The scores fall into
// steps (see the Score constants), so tiers are named by step rather than
// by an arbitrary number: 0.90 and 0.95 would behave identically today.
// Tuning after real runs changes this table, not the dialog that offers it.
type Tier string

const (
	// TierExact applies exact artist + album, or exact artist + title on
	// the artist's own release (0.95 and up). The default for many files.
	TierExact Tier = "exact"
	// TierCompilation also applies an exact title found only on a
	// compilation (0.85 and up).
	TierCompilation Tier = "compilation"
	// TierBest applies the best candidate whatever its score, as long as it
	// reaches BestFloor.
	TierBest Tier = "best"
	// TierAsk never applies; the candidates are shown to choose from. The
	// default for one file.
	TierAsk Tier = "ask"
)

// BestFloor is the score under which a catalog's results are noise: TierBest
// never applies below it, and MusicBrainz candidates under it are not even
// sent to the Cover Art Archive (TC-0228 Q1).
const BestFloor = 0.5

// Tiers lists every tier, strictest to loosest, then TierAsk.
var Tiers = []Tier{TierExact, TierCompilation, TierBest, TierAsk}

// Min is the lowest score the tier applies; ok is false for TierAsk and an
// unknown tier, which apply nothing.
func (t Tier) Min() (min float64, ok bool) {
	switch t {
	case TierExact:
		return ScoreEdition, true
	case TierCompilation:
		return ScoreLoose, true
	case TierBest:
		return BestFloor, true
	}
	return 0, false
}

// Accepts reports whether a candidate with this score may be applied
// without asking.
func (t Tier) Accepts(score float64) bool {
	min, ok := t.Min()
	return ok && score >= min
}

// ParseTier checks a tier name from a request.
func ParseTier(s string) (Tier, error) {
	for _, t := range Tiers {
		if string(t) == s {
			return t, nil
		}
	}
	return "", fmt.Errorf("unknown auto-apply tier %q (want exact, compilation, best or ask)", s)
}
