package passwords

import (
	"strings"
	"testing"
)

// uncommon builds an n-character password that is not on the list.
func uncommon(n int) string { return strings.Repeat("q7", n)[:n] }

func TestCheckBoundaryLengths(t *testing.T) {
	for _, tc := range []struct {
		p   Policy
		min int
	}{{Home, 8}, {Standard, 12}, {Exposed, 14}} {
		if tc.p.MinLength() != tc.min {
			t.Fatalf("%s: MinLength %d, want %d", tc.p, tc.p.MinLength(), tc.min)
		}
		if err := Check(tc.p, "alice", uncommon(tc.min-1)); err == nil {
			t.Errorf("%s: %d characters accepted", tc.p, tc.min-1)
		}
		if err := Check(tc.p, "alice", uncommon(tc.min)); err != nil {
			t.Errorf("%s: %d characters refused: %v", tc.p, tc.min, err)
		}
	}
}

func TestCheckCountsCharactersNotBytes(t *testing.T) {
	// Eight characters, sixteen bytes: meets home's minimum.
	if err := Check(Home, "alice", "éèêëàâäç"); err != nil {
		t.Fatalf("8 two-byte characters refused: %v", err)
	}
	// Seven characters, fourteen bytes: does not.
	if err := Check(Home, "alice", "éèêëàâä"); err == nil {
		t.Fatal("7 two-byte characters accepted")
	}
}

func TestCheck72ByteCap(t *testing.T) {
	if err := Check(Exposed, "alice", uncommon(72)); err != nil {
		t.Fatalf("72 bytes refused: %v", err)
	}
	err := Check(Exposed, "alice", uncommon(73))
	if err == nil || !strings.Contains(err.Error(), "72 bytes") {
		t.Fatalf("73 bytes: got %v, want the 72-byte error", err)
	}
	// 37 two-byte characters = 74 bytes: over the cap though only 37 long.
	if err := Check(Home, "alice", strings.Repeat("é", 37)); err == nil {
		t.Fatal("74 bytes of accented characters accepted")
	}
}

func TestCheckRejectsUsername(t *testing.T) {
	if err := Check(Home, "longusername", "LongUserName"); err == nil {
		t.Fatal("password equal to the username (other case) accepted")
	}
	if err := Check(Home, "", uncommon(8)); err != nil {
		t.Fatalf("no username: %v", err)
	}
}

func TestCheckRejectsCommon(t *testing.T) {
	for _, pw := range []string{"password", "PASSWORD", "baseball", "12345678"} {
		if !IsCommon(pw) {
			t.Errorf("%q not on the list", pw)
		}
		if err := Check(Home, "alice", pw); err == nil {
			t.Errorf("common password %q accepted", pw)
		}
	}
	if IsCommon(uncommon(10)) {
		t.Error("made-up password reported common")
	}
	if IsCommon("") {
		t.Error("empty string reported common")
	}
}

func TestParseAndOrder(t *testing.T) {
	for _, s := range []string{"home", " Standard ", "EXPOSED"} {
		if _, err := Parse(s); err != nil {
			t.Errorf("Parse(%q): %v", s, err)
		}
	}
	for _, s := range []string{"", "strict", "none"} {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) accepted", s)
		}
	}
	if Stricter(Home, Exposed) != Exposed || Stricter(Exposed, Standard) != Exposed {
		t.Error("Stricter picks the weaker policy")
	}
	if Stricter(Standard, "") != Standard || Stricter("", Home) != Home {
		t.Error("an empty policy won over a real one")
	}
	if !Exposed.AtLeast(Standard) || Home.AtLeast(Standard) {
		t.Error("AtLeast ordering")
	}
	if Home.Cost() != 10 || Standard.Cost() != 11 || Exposed.Cost() != 12 {
		t.Error("costs are 10/11/12 (TC-0183)")
	}
}
