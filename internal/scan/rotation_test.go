package scan

import (
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
)

func TestDisplayRotation(t *testing.T) {
	for in, want := range map[int]int{0: 0, -90: 90, 90: 270, 180: 180, -180: 180, 270: 90, -270: 270, 360: 0, 45: 0} {
		if got := DisplayRotation(in); got != want {
			t.Errorf("DisplayRotation(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestVideoSubdocRotation(t *testing.T) {
	if got := videoSubdoc(mediainfo.Tech{Rotation: -90})["rotation"]; got != 90 {
		t.Errorf("rotation = %v, want 90", got)
	}
	if _, ok := videoSubdoc(mediainfo.Tech{})["rotation"]; ok {
		t.Error("an unrotated video must not store a rotation")
	}
}
