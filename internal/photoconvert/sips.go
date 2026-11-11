package photoconvert

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/tidecomb/tidecomb-server/internal/nice"
)

// sipsBackend drives macOS's built-in `sips`, which is ImageIO with a
// command line in front of it: it reads camera RAW (including CR2) and
// writes HEIC and JPEG with no dependency to install or redistribute.
//
// That last part is the whole reason it exists here. The .app bundle
// already vendors ffmpeg, exiftool, kid3 and libheif; shipping libvips and
// its RAW/HEIC delegates as well would add tens of megabytes and another
// license to audit for a feature the operating system already performs.
//
// Its develop is ImageIO's, with no exposure knob to turn — the same
// accepted tradeoff as the vips backend, from a different engine.
type sipsBackend struct{}

func (sipsBackend) Name() string { return "sips" }

// Available is memoized only for symmetry with vips; the check is a
// LookPath, so it is cheap either way.
func (sipsBackend) Available() bool { return haveSips() }

// Supports: ImageIO has written both formats since HEIF encoding shipped in
// macOS 10.13, which is far older than anything this server runs on, so
// there is nothing to probe — unlike libvips, whose encoders are optional
// compile-time delegates.
func (sipsBackend) Supports(Format) bool { return haveSips() }

var haveSips = sync.OnceValue(func() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	_, err := exec.LookPath("sips")
	return err == nil
})

// Convert runs one sips invocation.
//
// sips is checked twice on purpose: it exits 0 while printing "Error N" to
// stderr for some unreadable inputs, so a missing (or empty) output file is
// treated as a failure regardless of the exit status. Without that, a batch
// would report files as converted and then retire originals whose
// replacement never existed.
func (b sipsBackend) Convert(ctx context.Context, src, dst string, f Format, quality int) error {
	out, err := nice.CommandContext(ctx, "sips", sipsArgs(src, dst, f, quality)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("sips: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if st, serr := os.Stat(dst); serr != nil || st.Size() == 0 {
		return fmt.Errorf("sips wrote no output: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// sipsArgs builds the command line, split out so the encoding decisions are
// testable on a machine without sips.
//
// formatOptions takes the quality as a percentage for both formats; sips
// names its HEIC format "heic" even though the container is HEIF.
func sipsArgs(src, dst string, f Format, quality int) []string {
	name := "jpeg"
	if f == HEIC {
		name = "heic"
	}
	return []string{
		src,
		"-s", "format", name,
		"-s", "formatOptions", strconv.Itoa(encoderQuality(f, quality)),
		"--out", dst,
	}
}
