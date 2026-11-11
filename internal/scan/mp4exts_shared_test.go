package scan

import (
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/chapterwrite"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
	"github.com/tidecomb/tidecomb-server/internal/thumbembed"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// TestMP4ExtsMatchSubwrite keeps five copies of the same list honest —
// except thumbembed's, which is now a documented, narrower subset: see
// below.
//
// internal/subwrite needs to know which containers can carry a mov_text
// track, internal/chapterwrite which it may rewrite to hold chapters,
// internal/videocut which it may cut losslessly, and internal/thumbembed
// which it may rewrite to embed a cover. All four used to be exactly this
// package's mp4Exts, and none can import this package — scan is the
// pipeline and all four are leaf writers, so sharing would invert the
// dependency — so each carries its own copy.
//
// This test lives here because this is the only package that can see all
// five. A divergence in the subwrite, chapterwrite or videocut copy
// becomes a build failure instead of a file that silently refuses a
// transcript, a chapter edit or a cut; thumbembed's deliberate divergence
// (.mov) is asserted explicitly instead, so a *further*, accidental
// divergence still fails the build the same way.
func TestMP4ExtsMatchSubwrite(t *testing.T) {
	for ext := range mp4Exts {
		if !subwrite.Supported("x" + ext) {
			t.Errorf("scan knows %s as an MP4 container but subwrite refuses it", ext)
		}
		if !chapterwrite.Supported("x" + ext) {
			t.Errorf("scan knows %s as an MP4 container but chapterwrite refuses it", ext)
		}
		if !videocut.Supported("x" + ext) {
			t.Errorf("scan knows %s as an MP4 container but videocut refuses it", ext)
		}
	}
	// And the other direction: subwrite, chapterwrite and videocut must
	// not accept something this package does not treat as an MP4
	// container.
	for _, ext := range []string{".mp4", ".m4v", ".mov", ".m4a", ".m4b"} {
		if subwrite.Supported("x"+ext) != mp4Exts[ext] {
			t.Errorf("%s: subwrite=%v scan=%v", ext, subwrite.Supported("x"+ext), mp4Exts[ext])
		}
		if chapterwrite.Supported("x"+ext) != mp4Exts[ext] {
			t.Errorf("%s: chapterwrite=%v scan=%v", ext, chapterwrite.Supported("x"+ext), mp4Exts[ext])
		}
		if videocut.Supported("x"+ext) != mp4Exts[ext] {
			t.Errorf("%s: videocut=%v scan=%v", ext, videocut.Supported("x"+ext), mp4Exts[ext])
		}
	}
	for _, ext := range []string{".mkv", ".avi", ".wmv", ".mp3", ".flac", ".webm"} {
		if subwrite.Supported("x" + ext) {
			t.Errorf("subwrite accepts %s, which is not an MP4 container", ext)
		}
		if chapterwrite.Supported("x" + ext) {
			t.Errorf("chapterwrite accepts %s, which is not an MP4 container", ext)
		}
		if videocut.Supported("x" + ext) {
			t.Errorf("videocut accepts %s, which is not an MP4 container", ext)
		}
	}

	// The third copy: everything scan calls an MP4 container *except*
	// .mov, which thumbembed refuses on its own — see thumbembed's
	// mp4Exts doc comment. ffmpeg's "mov" muxer flavor cannot carry a
	// disposition=attached_pic stream at all (verified across codecs and
	// bit depths, unrelated to the container's actual content), and the
	// "mp4" flavor that can refuses the Apple-only companion tracks a
	// real .mov commonly carries — so accepting .mov here would mean
	// either a silent no-op cover (caught, but only after a failed write)
	// or silently dropping tracks nothing asked to drop.
	for _, ext := range []string{".mp4", ".m4v", ".m4a", ".m4b"} {
		if !thumbembed.Supported("x" + ext) {
			t.Errorf("thumbembed refuses %s, which scan treats as an ordinary MP4 container", ext)
		}
	}
	if thumbembed.Supported("x.mov") {
		t.Error("thumbembed accepts .mov — this is meant to be a deliberate, documented exclusion; if a real fix landed, update this test (and its comment) rather than deleting the check")
	}
	for _, ext := range []string{".mkv", ".avi", ".wmv", ".mp3", ".flac", ".webm"} {
		if thumbembed.Supported("x" + ext) {
			t.Errorf("thumbembed accepts %s — remux would mux it as MP4 under its own name", ext)
		}
	}
}
