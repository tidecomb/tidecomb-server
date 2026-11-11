package photoconvert

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tidecomb/tidecomb-server/internal/nice"
	"github.com/tidecomb/tidecomb-server/internal/photometa"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// vipsBackend drives the `vips` CLI — libvips, the closest thing photos have
// to ffmpeg: a streaming, low-memory engine that encodes JPEG (libjpeg) and
// HEIC (libheif). It is the Linux/container engine; Immich uses the same
// library for the same reasons.
//
// RAW never reaches libvips as RAW. See Convert.
type vipsBackend struct{}

func (vipsBackend) Name() string { return "vips" }

func (vipsBackend) Available() bool { return haveVips() }

// Supports **encodes a test image** rather than asking which operations were
// registered, because those are different questions and the difference is
// not academic: libvips can report `heifsave` while libheif has only a
// *decoder* plugin (libde265) and no HEVC *encoder* (x265), so every save
// fails with "Unsupported compression". A registry check passes there and
// hands the user a format that cannot write a single file. The probe runs
// once per format and costs two execs on an 8x8 image.
func (vipsBackend) Supports(f Format) bool {
	if f == HEIC {
		return vipsCanHEIC()
	}
	return vipsCanJPEG()
}

var haveVips = sync.OnceValue(func() bool {
	_, err := exec.LookPath("vips")
	return err == nil
})

var (
	vipsCanHEIC = sync.OnceValue(func() bool { return vipsProbe(HEIC) })
	vipsCanJPEG = sync.OnceValue(func() bool { return vipsProbe(JPEG) })
)

// vipsProbe reports whether this build can actually write f, by writing one.
func vipsProbe(f Format) bool {
	if !haveVips() {
		return false
	}
	dir, err := os.MkdirTemp("", "vips-probe-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(dir)

	// A 3-band image, not the 1-band default: a mono source would let a
	// build through that cannot write the colour subsampling real photos use.
	src := filepath.Join(dir, "probe.v")
	if err := exec.Command("vips", "black", src, "8", "8", "--bands", "3").Run(); err != nil {
		return false
	}
	dst := filepath.Join(dir, "probe"+f.Ext())
	if err := exec.Command("vips", vipsArgs(src, dst, f, 50)...).Run(); err != nil {
		return false
	}
	st, err := os.Stat(dst)
	return err == nil && st.Size() > 0
}

// haveDcraw reports whether LibRaw's dcraw_emu is installed.
var haveDcraw = sync.OnceValue(func() bool {
	_, err := exec.LookPath("dcraw_emu")
	return err == nil
})

// Convert encodes src into dst.
//
// **A RAW source is always developed by dcraw_emu first**, never handed to
// libvips as RAW. Two reasons, and the first one is not a preference:
//
//   - CR2 *is* a TIFF container, so libvips' content sniffing picks tiffload
//     and reads the file as a plain TIFF — which either errors ("TIFF
//     directory is missing required ImageLength") or, worse, silently
//     succeeds on some other IFD and encodes pixels that are not the photo.
//     Whether the build has magickload makes no difference; the loader is
//     chosen by sniffing, and the RAW-aware one loses.
//   - The develop is the point. Exposure is the one correction a later edit
//     of a JPEG cannot recover well, and dcraw's histogram auto-brightness
//     is what applies it (it is on unless -W is passed, and it is not).
func (b vipsBackend) Convert(ctx context.Context, src, dst string, f Format, quality int) error {
	if !scan.IsRawPhoto(src) {
		return vipsSave(ctx, src, dst, f, quality)
	}
	if !haveDcraw() {
		return fmt.Errorf("converting RAW needs LibRaw's dcraw_emu (package libraw-bin), which is not installed")
	}
	tmp, err := developRaw(ctx, src, filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := vipsSave(ctx, tmp, dst, f, quality); err != nil {
		return err
	}
	// dcraw writes a bare TIFF, so the develop drops every EXIF/XMP tag the
	// camera recorded. Without this the converted file would index with no
	// date, no camera and no GPS — losing exactly what makes these photos
	// findable, and silently, since the conversion itself succeeded.
	return copyRawMetadata(ctx, src, dst)
}

// vipsSave runs one `vips copy`, letting the suffix pick loader and saver.
//
// Metadata rides along for non-RAW sources: libvips copies EXIF/XMP by
// default (there is no -strip here on purpose).
func vipsSave(ctx context.Context, src, dst string, f Format, quality int) error {
	out, err := nice.CommandContext(ctx, "vips", vipsArgs(src, dst, f, quality)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("vips: %v: %s", err, vipsMessage(out))
	}
	return nil
}

// developRaw turns a RAW file into a TIFF with LibRaw's dcraw_emu, returning
// the temp file's path for the caller to encode and remove.
//
// -w takes the camera's own white balance rather than dcraw's guess, -T
// writes TIFF, and **-Z - writes it to stdout**. That last one matters:
// -Z takes a filename *suffix rule*, not a path, so passing a temp path
// there is at best undefined and at worst drops a stray developed TIFF into
// the user's library next to the original. Piping sidesteps the question.
func developRaw(ctx context.Context, src, dir string) (string, error) {
	tmp, err := os.CreateTemp(dir, ".raw-*.tiff")
	if err != nil {
		return "", err
	}
	defer tmp.Close()

	var stderr bytes.Buffer
	cmd := nice.CommandContext(ctx, "dcraw_emu", dcrawArgs(src)...)
	cmd.Stdout = tmp
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		os.Remove(tmp.Name())
		return "", fmt.Errorf("dcraw_emu: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	// dcraw_emu exits 0 on some unreadable inputs, so the output file is
	// the real test — as with sips.
	if st, err := tmp.Stat(); err != nil || st.Size() == 0 {
		os.Remove(tmp.Name())
		return "", fmt.Errorf("dcraw_emu produced no image: %s", strings.TrimSpace(stderr.String()))
	}
	return tmp.Name(), nil
}

func dcrawArgs(src string) []string {
	return []string{"-w", "-T", "-Z", "-", src}
}

// copyRawMetadata restores the original's tags onto the converted file.
//
// Orientation is deliberately reset: dcraw has already rotated the pixels
// (it honors the camera's flip by default), so carrying the original's
// Orientation across would rotate the image a second time in every viewer.
func copyRawMetadata(ctx context.Context, src, dst string) error {
	if !photometa.Available() {
		return fmt.Errorf("exiftool is required to carry metadata onto a converted RAW file")
	}
	out, err := nice.CommandContext(ctx, "exiftool", exiftoolCopyArgs(src, dst)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("exiftool (copying metadata): %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func exiftoolCopyArgs(src, dst string) []string {
	return []string{
		"-TagsFromFile", src,
		"-all:all",
		"-Orientation#=1",
		"-overwrite_original",
		dst,
	}
}

// vipsArgs builds the encode command line, split out so the encoding
// decisions are testable without libvips installed.
//
// The target options are appended to the destination filename in libvips'
// own bracket syntax, which is how its CLI takes saver arguments.
func vipsArgs(src, dst string, f Format, quality int) []string {
	opts := fmt.Sprintf("Q=%d", encoderQuality(f, quality))
	if f == HEIC {
		// Be explicit rather than inheriting a build default: libheif can
		// also write AV1 (AVIF), and a file named .heic that holds AV1 is
		// unreadable by the Apple stack this format exists to serve.
		opts += ",compression=hevc"
	}
	return []string{"copy", src, dst + "[" + opts + "]"}
}

// vipsMessage strips libvips' warning chatter from a failure.
//
// A single CR2 produces a dozen "Photometric tag is missing" lines before
// the one line that says what actually went wrong, and the whole lot ends
// up in a per-file failure reason the user has to read in a modal.
func vipsMessage(out []byte) string {
	var keep []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.Contains(line, "VIPS-WARNING") || strings.Contains(line, "VIPS-INFO") {
			continue
		}
		keep = append(keep, line)
	}
	if len(keep) == 0 {
		return strings.TrimSpace(string(out))
	}
	return strings.Join(keep, "; ")
}
