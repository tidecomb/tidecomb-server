package x265

import (
	"slices"
	"testing"
)

func TestPoolParam(t *testing.T) {
	broken := []byte("x265 [warning]: No thread pool allocated, --wpp disabled\n")
	if got := poolParam(broken, 12); got != "pools=12" {
		t.Errorf("no pool: got %q, want pools=12", got)
	}
	healthy := []byte("x265 [info]: Thread pool created using 12 threads\n")
	if got := poolParam(healthy, 12); got != "" {
		t.Errorf("own pool: got %q, want nothing", got)
	}
}

func TestArgs(t *testing.T) {
	if got := Args("", ""); got != nil {
		t.Errorf("nothing to pass: got %q", got)
	}
	want := []string{"-x265-params", "pools=4:wpp=0"}
	if got := Args("pools=4", "wpp=0"); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
