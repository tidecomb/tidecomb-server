package db

import (
	"context"
	"sort"
	"testing"
)

// putSigned stores a file and stamps its csig the way the scanner does —
// csig is not a field on File, it is patched into the document.
func putSigned(t *testing.T, s *Store, library, path, csig string) {
	t.Helper()
	ctx := context.Background()
	f := File{ID: NewID(), Library: library, Path: path, Type: "photo",
		Size: 100, Mtime: 1, LastSeen: 1}
	if err := s.PutFile(ctx, f); err != nil {
		t.Fatal(err)
	}
	if csig == "" {
		return
	}
	if err := s.ApplyPatches(ctx, []Patch{{ID: f.ID, Set: map[string]any{"csig": csig}}}); err != nil {
		t.Fatalf("set csig: %v", err)
	}
}

func TestKnownCsigs(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	putSigned(t, s, "photos", "a.jpg", "aaaa1111")
	putSigned(t, s, "photos", "b.jpg", "bbbb2222")
	putSigned(t, s, "photos", "unsigned.jpg", "")

	got, err := s.KnownCsigs(ctx, "photos", []string{"aaaa1111", "cccc3333"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "aaaa1111" {
		t.Fatalf("got %v, want [aaaa1111]", got)
	}
}

// The probe must not report content from a library the caller was not
// asking about — that is the disclosure the per-library scoping prevents.
func TestKnownCsigsIsScopedToOneLibrary(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	putSigned(t, s, "photos", "a.jpg", "shared")
	putSigned(t, s, "private", "a.jpg", "shared")

	got, err := s.KnownCsigs(ctx, "photos", []string{"shared"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %v, want one match from the named library only", got)
	}

	got, err = s.KnownCsigs(ctx, "elsewhere", []string{"shared"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("got %v, want nothing for a library holding none of them", got)
	}
}

// A signature held by several files answers once: this is set membership,
// and a caller counting the result should not see a file count.
func TestKnownCsigsReportsEachSignatureOnce(t *testing.T) {
	s := openTest(t)
	putSigned(t, s, "photos", "a.jpg", "dupe")
	putSigned(t, s, "photos", "copy-of-a.jpg", "dupe")

	got, err := s.KnownCsigs(context.Background(), "photos", []string{"dupe"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %v, want one entry for one signature", got)
	}
}

// "I have nothing to ask about" is a normal state for an incremental
// backup, not an error.
func TestKnownCsigsEmptyInput(t *testing.T) {
	s := openTest(t)
	for _, in := range [][]string{nil, {}, {"", ""}} {
		got, err := s.KnownCsigs(context.Background(), "photos", in)
		if err != nil {
			t.Fatalf("%v: %v", in, err)
		}
		if len(got) != 0 {
			t.Errorf("%v: got %v, want none", in, got)
		}
	}
}

// Chunking must not change the answer. Deliberately larger than
// csigProbeChunk so more than one batch runs.
func TestKnownCsigsChunksLargeInputs(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	var ask []string
	want := map[string]bool{}
	for i := range csigProbeChunk*2 + 25 {
		sig := "sig-" + itoa(i)
		ask = append(ask, sig)
		// Store every third one.
		if i%3 == 0 {
			putSigned(t, s, "photos", "f"+itoa(i)+".jpg", sig)
			want[sig] = true
		}
	}
	got, err := s.KnownCsigs(ctx, "photos", ask)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d matches, want %d", len(got), len(want))
	}
	sort.Strings(got)
	for _, g := range got {
		if !want[g] {
			t.Errorf("unexpected match %q", g)
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}
