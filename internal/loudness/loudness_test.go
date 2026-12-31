package loudness

import (
	"errors"
	"strings"
	"testing"
)

func block(i, peak string) string {
	return "[Parsed_ebur128_0 @ 0x788ac2cb40] Summary:\n\n  Integrated loudness:\n    I:         " + i +
		" LUFS\n    Threshold: -13.7 LUFS\n\n  Loudness range:\n    LRA:         0.0 LU\n    Threshold: -23.7 LUFS\n" +
		"    LRA low:    -3.7 LUFS\n    LRA high:   -3.7 LUFS\n\n  True peak:\n    Peak:       " + peak + " dBFS\n"
}

func TestParse(t *testing.T) {
	for _, c := range []struct {
		name, log string
		want      Result
		ok        bool
	}{
		{"measured", block("-17.2", "-4.3"), Result{Integrated: -17.2, TruePeak: -4.3}, true},
		{"peak above full scale", block("-4.9", "1.2"), Result{Integrated: -4.9, TruePeak: 1.2}, true},
		{"silent", block("-70.0", "-inf"), Result{Silent: true}, true},
		{"too short to measure", block("-70.0", "-18.1"), Result{Silent: true}, true},
		{"two parts keep the loudest", block("-20.0", "-3.0") + block("-12.0", "-6.0"), Result{Integrated: -12, TruePeak: -3}, true},
		{"a silent part is ignored", block("-70.0", "-inf") + block("-12.0", "-6.0"), Result{Integrated: -12, TruePeak: -6}, true},
		{"a tag that looks like a result", "    comment : Summary: Integrated loudness: I: -3.0 LUFS True peak: Peak: 0.0 dBFS\n" + block("-12.0", "-6.0"),
			Result{Integrated: -12, TruePeak: -6}, true},
		{"nan", block("nan", "nan"), Result{Silent: true}, false},
		{"nothing", "size=N/A time=N/A", Result{Silent: true}, false},
	} {
		if got, ok := parse(c.log); got != c.want || ok != c.ok {
			t.Errorf("%s: got %+v, %v; want %+v, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

// Only ffmpeg's own verdict may be recorded against a file.
func TestAboutTheFile(t *testing.T) {
	for code, want := range map[int]bool{-1: false, 0: false, 1: true, 126: false, 127: false, 183: true, 234: true, 255: false} {
		if aboutTheFile(code) != want {
			t.Errorf("exit %d: got %v", code, !want)
		}
	}
}

func TestTailKeepsTheEnd(t *testing.T) {
	w := &tail{max: 10}
	for range 100 {
		w.Write([]byte("abcdefg"))
	}
	w.Write([]byte("the end"))
	if s := w.String(); !strings.HasSuffix(s, "the end") || len(s) > 30 {
		t.Errorf("kept %q", s)
	}
	if m := toolMessage(strings.Repeat("x ", 400)+"last words", errors.New("exit")); !strings.HasSuffix(m, "last words") {
		t.Errorf("message %q", m)
	}
}
