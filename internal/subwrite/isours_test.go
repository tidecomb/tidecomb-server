package subwrite

import (
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/cutover"
)

// TestIsOurs: both this server's transcript name and, during the rename's
// cutover (TC-0181), the old one mark a track as ours; ffmpeg's default and
// anything else do not.
func TestIsOurs(t *testing.T) {
	for h, want := range map[string]bool{
		HandlerName:               true,
		cutover.LegacyHandlerName: true,
		"SubtitleHandler":         false,
		"":                        false,
	} {
		if IsOurs(h) != want {
			t.Errorf("IsOurs(%q) = %v, want %v", h, !want, want)
		}
	}
}
