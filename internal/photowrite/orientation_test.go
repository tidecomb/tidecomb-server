package photowrite

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// matrix is a 2x2 transform in screen coordinates (x right, y down).
type matrix [4]int

func (a matrix) times(b matrix) matrix {
	return matrix{
		a[0]*b[0] + a[1]*b[2], a[0]*b[1] + a[1]*b[3],
		a[2]*b[0] + a[3]*b[2], a[2]*b[1] + a[3]*b[3],
	}
}

// The display transform each EXIF orientation names, written from the EXIF
// definitions rather than from the table under test.
func exifMatrices() [9]matrix {
	var (
		identity = matrix{1, 0, 0, 1}
		flipH    = matrix{-1, 0, 0, 1}
		cw90     = matrix{0, -1, 1, 0}
		cw180    = cw90.times(cw90)
		cw270    = cw180.times(cw90)
	)
	return [9]matrix{
		{}, identity, flipH, cw180,
		cw180.times(flipH), // 4: flip vertical
		cw270.times(flipH), // 5: flip horizontal, then 270 clockwise
		cw90,
		cw90.times(flipH), // 7: flip horizontal, then 90 clockwise
		cw270,
	}
}

func TestTurnOrientation(t *testing.T) {
	m := exifMatrices()
	cw90 := matrix{0, -1, 1, 0}
	for o := 1; o <= 8; o++ {
		for _, degrees := range []int{90, 180, -90, 270, 360, 0} {
			want := m[o]
			for range quarterTurns(degrees) {
				want = cw90.times(want)
			}
			if got := TurnOrientation(o, degrees); m[got] != want {
				t.Errorf("TurnOrientation(%d, %d) = %d, which is not that turn", o, degrees, got)
			}
		}
	}
	for _, invalid := range []int{0, -1, 9} {
		if got := TurnOrientation(invalid, 90); got != 6 {
			t.Errorf("TurnOrientation(%d, 90) = %d, want 6 (an invalid value shows as 1)", invalid, got)
		}
	}
}

// irot counts counter-clockwise, so its turns have to agree with EXIF's.
func TestTurnIrot(t *testing.T) {
	for irot := 0; irot < 4; irot++ {
		for _, degrees := range []int{90, 180, -90} {
			got := irotOrientation[turnIrot(irot, degrees)]
			if want := TurnOrientation(irotOrientation[irot], degrees); got != want {
				t.Errorf("irot %d turned %d shows as orientation %d, want %d", irot, degrees, got, want)
			}
		}
	}
}

func TestParseOrientation(t *testing.T) {
	s, err := parseOrientation([]byte(`[{"SourceFile":"a.heic","File:FileType":"HEIC",
		"QuickTime:Rotation":3,"Doc1:QuickTime:Copy1:Rotation":0,
		"IFD0:Orientation":6,"IFD1:Copy1:Orientation":6,"XMP-tiff:Copy2:Orientation":8,
		"Doc2:IFD0:Orientation":1}]`))
	if err != nil {
		t.Fatal(err)
	}
	if s.fileType != "HEIC" || s.ifd0 != 6 || s.ifd1 != 6 || s.xmp != 8 ||
		!s.hasPrimaryIrot || s.primaryIrot != 3 || s.mirrored || !slices.Equal(s.irots, []int{0, 3}) {
		t.Errorf("parsed %+v", s)
	}
	if err := s.check([]string{"HEIC"}); err != nil {
		t.Errorf("irot boxes that disagree: %v, want them accepted", err)
	}
	// Each is turned from where it is.
	args, turnedState := s.rotation(90)
	if !slices.Equal(turnedState.irots, []int{2, 3}) || turnedState.primaryIrot != 2 || turnedState.ifd0 != 3 {
		t.Errorf("turned %+v", turnedState)
	}
	if slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, "Rotation") }) {
		t.Errorf("exiftool would set every irot box to one value: %v", args)
	}
	var no *NotRotatableError

	for name, c := range map[string]struct {
		json   string
		refuse string
	}{
		"mirrored":                      {`"QuickTime:Rotation":0,"QuickTime:Mirroring":1`, "mirrored"},
		"no irot":                       {`"IFD0:Orientation":1`, "no rotation property"},
		"irot not on the primary image": {`"Doc1:QuickTime:Rotation":0`, "no rotation property"},
	} {
		s, err := parseOrientation([]byte(`[{"File:FileType":"HEIC",` + c.json + `}]`))
		if err != nil {
			t.Fatal(name, err)
		}
		if err := s.check([]string{"HEIC"}); !errors.As(err, &no) || !strings.Contains(err.Error(), c.refuse) {
			t.Errorf("%s: %v, want a refusal mentioning %q", name, err, c.refuse)
		}
	}
}

func need(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
}

func command(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", name, err, out)
	}
	return out
}

// card is a 96x64 picture whose only red part is its top-left corner.
func card(t *testing.T, path string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 96, 64))
	for y := range 64 {
		for x := range 96 {
			c := color.RGBA{0, 0, 255, 255}
			if x < 32 && y < 32 {
				c = color.RGBA{255, 0, 0, 255}
			}
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// redCorner is the corner of img that is red, and its width and height.
func redCorner(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	b := img.Bounds()
	var found []string
	for name, p := range map[string]image.Point{
		"top-left": {4, 4}, "top-right": {b.Dx() - 5, 4},
		"bottom-left": {4, b.Dy() - 5}, "bottom-right": {b.Dx() - 5, b.Dy() - 5},
	} {
		if r, _, blue, _ := img.At(p.X, p.Y).RGBA(); r > 0x8000 && blue < 0x8000 {
			found = append(found, name)
		}
	}
	return strings.Join(found, ",") + " " + strconv.Itoa(b.Dx()) + "x" + strconv.Itoa(b.Dy())
}

// The corner and size after 0, 1, 2 and 3 quarter turns to the right.
var turned = []string{"top-left 96x64", "top-right 64x96", "bottom-right 96x64", "bottom-left 64x96"}

// coded is a JPEG's stored pixels: image/jpeg ignores the orientation tag.
func coded(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRotateJPEG(t *testing.T) {
	need(t, "exiftool")
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jpg")
	card(t, path) // no EXIF at all
	before := coded(t, path)

	var sizes []int64
	for i, want := range []int{6, 3, 8, 1, 6} {
		if err := Rotate(path, 90); err != nil {
			t.Fatal(err)
		}
		s, err := readOrientation(path)
		if err != nil {
			t.Fatal(err)
		}
		if s.ifd0 != want {
			t.Fatalf("turn %d: orientation %d, want %d", i+1, s.ifd0, want)
		}
		if !bytes.Equal(coded(t, path), before) {
			t.Fatalf("turn %d changed the picture data", i+1)
		}
		st, _ := os.Stat(path)
		sizes = append(sizes, st.Size())

		if _, err := exec.LookPath("ffmpeg"); err == nil {
			out := filepath.Join(dir, "shown.png")
			command(t, "ffmpeg", "-v", "error", "-y", "-i", path, "-frames:v", "1", out)
			if got := redCorner(t, out); got != turned[(i+1)%4] {
				t.Errorf("turn %d shows %s, want %s", i+1, got, turned[(i+1)%4])
			}
		}
	}
	// Turning back to 1 keeps the tag, so nothing but its value changes.
	if slices.Min(sizes) != slices.Max(sizes) {
		t.Errorf("size changed between turns: %v", sizes)
	}
	if err := Rotate(path, -90); err != nil {
		t.Fatal(err)
	}
	if s, _ := readOrientation(path); s.ifd0 != 1 {
		t.Errorf("a turn left did not undo a turn right: orientation %d", s.ifd0)
	}
}

// pngChunks is a PNG's chunk types in order, and the bytes of its image data.
func pngChunks(t *testing.T, path string) (types []string, idat []byte) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for at := 8; at+8 <= len(data); {
		n := int(binary.BigEndian.Uint32(data[at:]))
		types = append(types, string(data[at+4:at+8]))
		if types[len(types)-1] == "IDAT" {
			idat = append(idat, data[at+8:at+8+n]...)
		}
		at += 12 + n
	}
	return types, idat
}

// pngCard is the card as a PNG with no metadata, like a screen capture.
func pngCard(t *testing.T, path string) {
	t.Helper()
	jpg := filepath.Join(t.TempDir(), "card.jpg")
	card(t, jpg)
	if err := os.WriteFile(path, coded(t, jpg), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRotatePNG(t *testing.T) {
	need(t, "exiftool")
	dir := t.TempDir()
	path := filepath.Join(dir, "a.png")
	pngCard(t, path)
	_, before := pngChunks(t, path)

	for i, want := range []int{6, 3, 8, 1} {
		if err := Rotate(path, 90); err != nil {
			t.Fatal(err)
		}
		if s, err := readOrientation(path); err != nil || s.ifd0 != want {
			t.Fatalf("turn %d: orientation %d (%v), want %d", i+1, s.ifd0, err, want)
		}
		types, idat := pngChunks(t, path)
		if !bytes.Equal(idat, before) {
			t.Fatalf("turn %d changed the picture data", i+1)
		}
		exif, image := slices.Index(types, "eXIf"), slices.Index(types, "IDAT")
		if exif < 0 || exif > image {
			t.Fatalf("turn %d: eXIf is not before the image data: %v", i+1, types)
		}
		if _, err := exec.LookPath("ffmpeg"); err == nil {
			out := filepath.Join(dir, "shown"+strconv.Itoa(i)+".png")
			command(t, "ffmpeg", "-v", "error", "-y", "-i", path, "-frames:v", "1", out)
			if got := redCorner(t, out); got != turned[(i+1)%4] {
				t.Errorf("turn %d shows %s, want %s", i+1, got, turned[(i+1)%4])
			}
		}
	}
}

// EXIF written as a text block is not where a viewer looks.
func TestRotatePNGWithTextExif(t *testing.T) {
	need(t, "exiftool")
	path := filepath.Join(t.TempDir(), "a.png")
	pngCard(t, path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A big-endian TIFF holding only Make, as hex in a tEXt chunk after IHDR.
	exif := "Exif\x00\x00MM\x00*\x00\x00\x00\x08\x00\x01\x01\x0f\x00\x02\x00\x00\x00\x04abc\x00\x00\x00\x00\x00"
	body := fmt.Sprintf("tEXtRaw profile type exif\x00\nexif\n%8d\n%x\n", len(exif), exif)
	chunk := binary.BigEndian.AppendUint32(nil, uint32(len(body)-4))
	chunk = append(chunk, body...)
	chunk = binary.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE([]byte(body)))
	const afterIHDR = 8 + 25
	data = slices.Concat(data[:afterIHDR], chunk, data[afterIHDR:])
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	var no *NotRotatableError
	if err := Rotate(path, 90); !errors.As(err, &no) || !strings.Contains(no.Reason, "text block") {
		t.Fatalf("%v, want the text block refusal", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, data) {
		t.Error("the refused file changed")
	}
}

// The embedded thumbnail and XMP have their own copies of the flag.
func TestRotateJPEGKeepsCopiesInStep(t *testing.T) {
	need(t, "exiftool")
	path := filepath.Join(t.TempDir(), "a.jpg")
	card(t, path)
	small := filepath.Join(t.TempDir(), "thumb.jpg")
	card(t, small)
	command(t, "exiftool", "-q", "-overwrite_original", "-ThumbnailImage<="+small, path)
	command(t, "exiftool", "-q", "-overwrite_original", "-n", "-IFD0:Orientation=1",
		"-IFD1:Orientation=1", "-XMP-tiff:Orientation=1", path)

	if err := Rotate(path, 180); err != nil {
		t.Fatal(err)
	}
	s, err := readOrientation(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.ifd0 != 3 || s.ifd1 != 3 || s.xmp != 3 {
		t.Errorf("IFD0 %d, IFD1 %d, XMP %d, want 3 in all", s.ifd0, s.ifd1, s.xmp)
	}
}

// heicOf encodes src with whichever encoder this machine has. Both write irot
// (and EXIF) for a source that has an EXIF orientation.
func heicOf(t *testing.T, src, dst string) {
	t.Helper()
	if _, err := exec.LookPath("heif-enc"); err == nil {
		command(t, "heif-enc", "-q", "90", "-o", dst, src)
		return
	}
	need(t, "sips")
	command(t, "sips", "-s", "format", "heic", src, "--out", dst)
}

func TestRotateHEIC(t *testing.T) {
	need(t, "exiftool")
	dir := t.TempDir()
	src := filepath.Join(dir, "src.jpg")
	card(t, src)
	// Stored as the card, shown a quarter turn right.
	command(t, "exiftool", "-q", "-overwrite_original", "-n", "-Orientation=6", src)
	path := filepath.Join(dir, "a.heic")
	heicOf(t, src, path)

	for i, want := range []struct{ irot, exif int }{{2, 3}, {1, 8}, {0, 1}, {3, 6}} {
		if err := Rotate(path, 90); err != nil {
			t.Fatal(err)
		}
		s, err := readOrientation(path)
		if err != nil {
			t.Fatal(err)
		}
		if s.irots[0] != want.irot || s.ifd0 != want.exif {
			t.Fatalf("turn %d: irot %d and EXIF %d, want %d and %d", i+1, s.irots[0], s.ifd0, want.irot, want.exif)
		}
		// libheif applies irot, so its output is what a viewer shows.
		if _, err := exec.LookPath("heif-convert"); err == nil {
			out := filepath.Join(dir, "shown"+strconv.Itoa(i)+".png")
			command(t, "heif-convert", path, out)
			if got := redCorner(t, out); got != turned[(i+2)%4] {
				t.Errorf("turn %d shows %s, want %s", i+1, got, turned[(i+2)%4])
			}
		}
	}
}

// An iPhone photo taken in portrait has irot boxes that differ. Two pictures
// in one file, each shown a different way, give the same.
func TestRotateHEICWithDifferingIrots(t *testing.T) {
	need(t, "exiftool", "heif-enc")
	dir := t.TempDir()
	var sources []string
	for _, orientation := range []string{"6", "3"} {
		src := filepath.Join(dir, "src"+orientation+".jpg")
		card(t, src)
		command(t, "exiftool", "-q", "-overwrite_original", "-n", "-Orientation="+orientation, src)
		sources = append(sources, src)
	}
	path := filepath.Join(dir, "a.heic")
	command(t, "heif-enc", "-q", "90", "-o", path, sources[0], sources[1])

	state := func() orientationState {
		t.Helper()
		s, err := readOrientation(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	original := state()
	if !slices.Equal(original.irots, []int{2, 3}) || original.primaryIrot != 3 {
		t.Fatalf("the synthetic file is not what this test needs: %+v", original)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	offsets, err := irotOffsets(bytes.NewReader(before), int64(len(before)))
	if err != nil || len(offsets) != 2 {
		t.Fatalf("irot boxes at %v (%v), want two", offsets, err)
	}

	// shown is the red corner of both pictures, as libheif draws them.
	shown := func(name string) []string {
		t.Helper()
		if _, err := exec.LookPath("heif-convert"); err != nil {
			return nil
		}
		command(t, "heif-convert", path, filepath.Join(dir, name+".png"))
		return []string{
			redCorner(t, filepath.Join(dir, name+"-1.png")),
			redCorner(t, filepath.Join(dir, name+"-2.png")),
		}
	}
	if got, want := shown("start"), []string{turned[1], turned[2]}; got != nil && !slices.Equal(got, want) {
		t.Fatalf("before rotating, shows %v, want %v", got, want)
	}

	for i, degrees := range []int{90, 90, -90, 180, 90} {
		if err := Rotate(path, degrees); err != nil {
			t.Fatal(err)
		}
		quarters := []int{1, 2, 1, 3, 0}[i] // turns from the start
		if got, want := shown(strconv.Itoa(i)), []string{turned[(1+quarters)%4], turned[(2+quarters)%4]}; got != nil && !slices.Equal(got, want) {
			t.Errorf("turn %d shows %v, want %v", i+1, got, want)
		}
		s := state()
		if want := turnIrot(3, quarters*90); s.primaryIrot != want || s.ifd0 != irotOrientation[want] {
			t.Errorf("turn %d: irot %d and EXIF %d, want %d and %d", i+1, s.primaryIrot, s.ifd0, want, irotOrientation[want])
		}
	}

	// A full turn later both boxes hold what they held.
	if got := state().irots; !slices.Equal(got, original.irots) {
		t.Errorf("irot %v after a full turn, want %v", got, original.irots)
	}
}

// A HEIC with no EXIF orientation is turned without exiftool writing at all.
func TestRotateHEICWithoutEXIF(t *testing.T) {
	need(t, "exiftool")
	dir := t.TempDir()
	src := filepath.Join(dir, "src.jpg")
	card(t, src)
	command(t, "exiftool", "-q", "-overwrite_original", "-n", "-Orientation=6", src)
	path := filepath.Join(dir, "a.heic")
	heicOf(t, src, path)
	command(t, "exiftool", "-q", "-overwrite_original", "-EXIF:all=", "-XMP:all=", path)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Rotate(path, 180); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	offsets, err := irotOffsets(bytes.NewReader(before), int64(len(before)))
	if err != nil || len(offsets) == 0 || len(after) != len(before) {
		t.Fatalf("irot boxes at %v (%v), size %d then %d", offsets, err, len(before), len(after))
	}
	for i := range after {
		if after[i] != before[i] && !slices.Contains(offsets, int64(i)) {
			t.Fatalf("byte %d changed outside an irot box", i)
		}
	}
}

func TestIrotOffsetsBadInput(t *testing.T) {
	for name, data := range map[string]string{
		"a box longer than the file": "\x00\x00\x00\xffmeta\x00\x00\x00\x00",
		"a box shorter than itself":  "\x00\x00\x00\x04meta\x00\x00\x00\x00",
		"a huge 64-bit size":         "\x00\x00\x00\x01meta\xff\xff\xff\xff\xff\xff\xff\xff",
	} {
		if got, err := irotOffsets(strings.NewReader(data), int64(len(data))); err == nil {
			t.Errorf("%s: %v, want an error", name, got)
		}
	}
}

func TestRotateRefusals(t *testing.T) {
	need(t, "exiftool")
	dir := t.TempDir()
	jpg := filepath.Join(dir, "a.jpg")
	card(t, jpg)
	data, err := os.ReadFile(jpg)
	if err != nil {
		t.Fatal(err)
	}
	// A JPEG under other names: refused for the name, or for not matching it.
	paths := []string{}
	for _, name := range []string{"a.png", "a.cr2", "a.mp4", "a.heic"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	// A HEIC with no irot: what an encoder writes for an unrotated source.
	if _, err := exec.LookPath("heif-enc"); err == nil {
		p := filepath.Join(dir, "plain.heic")
		command(t, "heif-enc", "-o", p, jpg)
		paths = append(paths, p)
	}
	for _, p := range paths {
		before, _ := os.ReadFile(p)
		var no *NotRotatableError
		if err := Rotate(p, 90); !errors.As(err, &no) {
			t.Errorf("%s: %v, want a refusal", filepath.Base(p), err)
		}
		if after, _ := os.ReadFile(p); !bytes.Equal(before, after) {
			t.Errorf("%s was written despite the refusal", filepath.Base(p))
		}
	}
}
