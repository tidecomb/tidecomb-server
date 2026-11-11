package keywords

import (
	"reflect"
	"testing"
)

func TestNormalize(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{nil, []string{}},
		{[]string{"Game", "SCREENSHOT"}, []string{"game", "screenshot"}},
		{[]string{"  Vacation  ", "vacation"}, []string{"vacation"}},   // trim + dedupe
		{[]string{"a", "", "  ", "b"}, []string{"a", "b"}},             // drop empties
		{[]string{"board game", "Board Game"}, []string{"board game"}}, // spaces kept, case-folded dupe
	}
	for _, c := range cases {
		got := Normalize(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("Normalize(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSplit(t *testing.T) {
	got := Split("Game, screenshot , ,GAME")
	want := []string{"game", "screenshot"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Split = %q, want %q", got, want)
	}
	if got := Split(""); len(got) != 0 {
		t.Errorf("Split(\"\") = %q, want empty", got)
	}
}

func TestJoin(t *testing.T) {
	if got := Join([]string{"game", "screenshot"}); got != "game, screenshot" {
		t.Errorf("Join = %q", got)
	}
}
