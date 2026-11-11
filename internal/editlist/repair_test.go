package editlist_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/editlist"
	"github.com/tidecomb/tidecomb-server/internal/editlist/editlisttest"
)

// elstOf returns the entries of the first elst in path, and asserts a free
// box of the expected size follows it (0 = no free box expected).
func elstOf(t *testing.T, path string, v1 bool, wantFree int) []entry {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.Index(b, []byte("elst"))
	if i < 4 {
		t.Fatal("no elst")
	}
	start := i - 4
	size := int(binary.BigEndian.Uint32(b[start:]))
	n := int(binary.BigEndian.Uint32(b[start+12:]))
	width := 12
	if v1 {
		width = 20
	}
	var es []entry
	for k := 0; k < n; k++ {
		e := b[start+16+k*width:]
		if v1 {
			es = append(es, entry{binary.BigEndian.Uint64(e), int64(binary.BigEndian.Uint64(e[8:])), int16(binary.BigEndian.Uint16(e[16:]))})
		} else {
			es = append(es, entry{uint64(binary.BigEndian.Uint32(e)), int64(int32(binary.BigEndian.Uint32(e[4:]))), int16(binary.BigEndian.Uint16(e[8:]))})
		}
	}
	after := start + size
	if wantFree > 0 {
		if string(b[after+4:after+8]) != "free" || int(binary.BigEndian.Uint32(b[after:])) != wantFree {
			t.Errorf("after elst: %q size %d, want a free box of %d", b[after+4:after+8], binary.BigEndian.Uint32(b[after:]), wantFree)
		}
	}
	return es
}

func TestRepair(t *testing.T) {
	const s = 1000
	const m = 90000
	whole := entry{246 * s, 0, 1}
	seg0 := entry{10 * s, 120, 1}
	cases := []struct {
		name    string
		v1      bool
		in      []entry
		want    []entry
		removed int
		err     error
	}{
		{"whole track twice", false, []entry{whole, whole}, []entry{whole}, 1, nil},
		{"whole track twice, v1", true, []entry{whole, whole}, []entry{whole}, 1, nil},
		{"duplicated first segment",
			false,
			[]entry{seg0, seg0, {10 * s, 10*m + 120, 1}, {10 * s, 20*m + 120, 1}},
			[]entry{seg0, {10 * s, 10*m + 120, 1}, {10 * s, 20*m + 120, 1}}, 1, nil},
		{"empty edits are not duplicates", false,
			[]entry{{s, -1, 1}, whole, {s, -1, 1}},
			[]entry{{s, -1, 1}, whole, {s, -1, 1}}, 0, nil},
		{"clean", false, []entry{whole}, []entry{whole}, 0, nil},
		{"overlap without a duplicate", false,
			[]entry{{10 * s, 0, 1}, {10 * s, 5 * m, 1}}, nil, 0, editlist.ErrNotRepairable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := file(t, "clip.mp4", c.v1, c.in...)
			before, _ := os.Stat(path)
			removed, err := editlist.Repair(path)
			if !errors.Is(err, c.err) {
				t.Fatalf("Repair err = %v, want %v", err, c.err)
			}
			if removed != c.removed {
				t.Errorf("removed = %d, want %d", removed, c.removed)
			}
			after, _ := os.Stat(path)
			if after.Size() != before.Size() {
				t.Errorf("size %d -> %d; Repair must not resize the file", before.Size(), after.Size())
			}
			if c.err != nil {
				return
			}
			width := 12
			if c.v1 {
				width = 20
			}
			got := elstOf(t, path, c.v1, c.removed*width)
			if len(got) != len(c.want) {
				t.Fatalf("entries = %v, want %v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Errorf("entry %d = %v, want %v", i, got[i], c.want[i])
				}
			}
			if still, _ := editlist.Replays(path); still {
				t.Error("Replays after Repair = true")
			}
		})
	}
}

func TestRepairFixtureReadsOnce(t *testing.T) {
	path := editlisttest.Doubled(t, t.TempDir(), 3)
	if n := videoPackets(t, path); n != 60 {
		t.Fatalf("fixture reads %d packets, want 60 — it no longer reproduces the bug", n)
	}
	if removed, err := editlist.Repair(path); err != nil || removed != 1 {
		t.Fatalf("Repair = %d, %v; want 1, nil", removed, err)
	}
	if n := videoPackets(t, path); n != 30 {
		t.Errorf("repaired file reads %d video packets, want 30", n)
	}
}

func videoPackets(t *testing.T, path string) int {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-count_packets",
		"-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("ffprobe output %q", out)
	}
	return n
}
