package photowrite

// Lossless rotation (TC-0242): a photo is turned by rewriting the flag that
// says how to show it, never its picture data. A JPEG's flag is the EXIF
// Orientation tag, and so is a PNG's (in its eXIf chunk, which exiftool puts
// before the image data: browsers ignore one that follows it, ffmpeg does
// not). A HEIC's is the irot item property, which is what macOS
// ImageIO and libheif follow (both ignore the EXIF value in a HEIC, measured
// on an iPhone photo). exiftool writes the EXIF values; irot.go turns irot.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// NotRotatableError is a file that cannot be turned by its flag, as opposed
// to a write that failed. Nothing has been written when it is returned.
type NotRotatableError struct{ Reason string }

func (e *NotRotatableError) Error() string { return e.Reason }

func notRotatable(reason string) error { return &NotRotatableError{Reason: reason} }

// turnedRight maps each EXIF orientation to the one that shows the same
// picture a further quarter turn clockwise. 1, 6, 3, 8 are the plain turns;
// 2, 7, 4, 5 the mirrored ones.
var turnedRight = [9]int{0, 6, 7, 8, 5, 2, 3, 4, 1}

// TurnOrientation is the EXIF orientation that shows the picture degrees
// clockwise from how o shows it. A value outside 1-8 counts as 1, which is
// how viewers treat it. degrees is a multiple of 90, and may be negative.
func TurnOrientation(o, degrees int) int {
	if o < 1 || o > 8 {
		o = 1
	}
	for range quarterTurns(degrees) {
		o = turnedRight[o]
	}
	return o
}

// quarterTurns is degrees as 0-3 clockwise quarter turns.
func quarterTurns(degrees int) int { return ((degrees/90)%4 + 4) % 4 }

// irotOrientation is the EXIF orientation equal to each irot value. irot
// counts quarter turns counter-clockwise.
var irotOrientation = [4]int{1, 8, 3, 6}

// turnIrot is irot turned degrees clockwise.
func turnIrot(irot, degrees int) int { return ((irot-quarterTurns(degrees))%4 + 4) % 4 }

// orientationState is what a file says about how to show it. An int field is
// 0 when the tag is absent and -1 when it holds something that is not a
// number.
type orientationState struct {
	fileType        string
	ifd0, ifd1, xmp int
	irots           []int // every irot box's value, in ascending order
	primaryIrot     int   // the primary image's
	hasPrimaryIrot  bool
	mirrored        bool // an imir box is present
	readError       string
}

// parseOrientation decodes `exiftool -j -n -a -G3:1:4` output. A key is
// [Doc<n>:]Group[:Copy<n>]:Tag, where a Doc prefix marks an item other than
// the primary image.
func parseOrientation(data []byte) (orientationState, error) {
	var docs []map[string]any
	var s orientationState
	if err := json.Unmarshal(data, &docs); err != nil || len(docs) != 1 {
		return s, fmt.Errorf("unreadable exiftool output")
	}
	for key, raw := range docs[0] {
		parts := strings.Split(key, ":")
		tag := parts[len(parts)-1]
		primary := !strings.HasPrefix(parts[0], "Doc")
		group := parts[0]
		if !primary && len(parts) > 1 {
			group = parts[1]
		}
		num := -1
		if f, ok := raw.(float64); ok {
			num = int(f)
		}
		switch {
		case tag == "FileType":
			s.fileType, _ = raw.(string)
		case tag == "Error":
			s.readError, _ = raw.(string)
		case group == "QuickTime" && tag == "Rotation":
			s.irots = append(s.irots, num)
			if primary {
				s.primaryIrot, s.hasPrimaryIrot = num, true
			}
		case group == "QuickTime" && tag == "Mirroring":
			s.mirrored = true
		case tag == "Orientation" && primary:
			switch group {
			case "IFD0":
				s.ifd0 = num
			case "IFD1":
				s.ifd1 = num
			case "XMP-tiff":
				s.xmp = num
			}
		}
	}
	slices.Sort(s.irots)
	return s, nil
}

// rotatableType is the exiftool FileType a path's extension promises, or the
// reason that kind of photo cannot be rotated.
func rotatableType(path string) ([]string, error) {
	switch ext := strings.ToLower(filepath.Ext(path)); ext {
	case ".jpg", ".jpeg":
		return []string{"JPEG"}, nil
	case ".heic", ".heif":
		return []string{"HEIC", "HEIF"}, nil
	case ".png":
		return []string{"PNG"}, nil
	default:
		return nil, notRotatable("only JPEG, HEIC and PNG photos can be rotated")
	}
}

func readOrientation(path string) (orientationState, error) {
	cmd := exec.Command("exiftool", "-j", "-n", "-a", "-G3:1:4",
		"-File:FileType", "-ExifTool:Error",
		"-IFD0:Orientation", "-IFD1:Orientation", "-XMP-tiff:Orientation",
		"-QuickTime:Rotation", "-QuickTime:Mirroring", path)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, runErr := cmd.Output()
	s, err := parseOrientation(out)
	if err != nil || s.readError != "" {
		msg := s.readError
		if msg == "" {
			msg = strings.TrimSpace(stderr.String())
		}
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		if msg == "" {
			msg = err.Error()
		}
		return s, errors.New("reading the photo's orientation: " + msg + unreadableSuffix(path))
	}
	return s, nil
}

// check refuses a file whose flag cannot be turned safely.
func (s orientationState) check(want []string) error {
	if !slices.Contains(want, s.fileType) {
		return notRotatable("the file's contents do not match its extension")
	}
	if s.fileType == "JPEG" || s.fileType == "PNG" {
		return nil
	}
	// imir and irot do not commute, and the specifications disagree on
	// which applies first, so turning a mirrored image could turn it the
	// wrong way.
	if s.mirrored {
		return notRotatable("this HEIC is stored mirrored, which rotating does not support")
	}
	// The property can be changed where it is, but not added.
	if !s.hasPrimaryIrot {
		return notRotatable("this HEIC has no rotation property (irot) to change")
	}
	if s.irots[0] < 0 || s.irots[len(s.irots)-1] > 3 {
		return notRotatable("this HEIC has a rotation property (irot) that cannot be read")
	}
	return nil
}

// CheckRotatable reports whether Rotate can turn the photo at path, without
// writing to it. A refusal is a *NotRotatableError.
func CheckRotatable(path string) error {
	_, err := inspect(path)
	return err
}

func inspect(path string) (orientationState, error) {
	want, err := rotatableType(path)
	if err != nil {
		return orientationState{}, err
	}
	s, err := readOrientation(path)
	if err != nil {
		return s, err
	}
	if err := s.check(want); err != nil {
		return s, err
	}
	if s.fileType == "PNG" {
		return s, checkTextExif(path)
	}
	return s, nil
}

// checkTextExif refuses a PNG that keeps EXIF as a hex dump in a text chunk
// ("Raw profile type", as ImageMagick has written it). exiftool reports its
// tags as the file's EXIF, and no browser reads an orientation from there.
func checkTextExif(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	// Chunks follow the 8-byte signature: length, type, data, CRC.
	var header [8]byte
	var keyword [32]byte
	for at := int64(8); ; {
		if _, err := f.ReadAt(header[:], at); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		length := int64(binary.BigEndian.Uint32(header[:4]))
		switch string(header[4:]) {
		case "tEXt", "zTXt", "iTXt":
			n, err := f.ReadAt(keyword[:min(length, int64(len(keyword)))], at+8)
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			for _, name := range []string{"Raw profile type exif\x00", "Raw profile type APP1\x00"} {
				if bytes.HasPrefix(keyword[:n], []byte(name)) {
					return notRotatable("this PNG keeps its EXIF in a text block, which viewers do not read")
				}
			}
		}
		at += 12 + length
	}
}

// heic reports whether the file's flag is irot.
func (s orientationState) heic() bool { return s.fileType == "HEIC" || s.fileType == "HEIF" }

// rotation is the exiftool assignments that turn a file in state s, and the
// state that they, with turnIrotBoxes for a HEIC, are meant to leave. EXIF
// and XMP copies of the flag are kept in step where the file already has them.
func (s orientationState) rotation(degrees int) (args []string, want orientationState) {
	want = s
	set := func(tag string, v int) { args = append(args, "-"+tag+"#="+strconv.Itoa(v)) }
	var orientation int
	if !s.heic() {
		orientation = TurnOrientation(s.ifd0, degrees)
		set("IFD0:Orientation", orientation)
		want.ifd0 = orientation
	} else {
		// Each box turns by the same amount from where it is, so images that
		// differ keep differing by as much.
		want.irots = make([]int, len(s.irots))
		for i, v := range s.irots {
			want.irots[i] = turnIrot(v, degrees)
		}
		slices.Sort(want.irots)
		want.primaryIrot = turnIrot(s.primaryIrot, degrees)
		orientation = irotOrientation[want.primaryIrot]
		if s.ifd0 != 0 {
			set("IFD0:Orientation", orientation)
			want.ifd0 = orientation
		}
	}
	// The thumbnail is stored unrotated like the picture, so it takes the
	// same value.
	if s.ifd1 != 0 {
		set("IFD1:Orientation", orientation)
		want.ifd1 = orientation
	}
	if s.xmp != 0 {
		set("XMP-tiff:Orientation", orientation)
		want.xmp = orientation
	}
	return args, want
}

// Rotate turns a JPEG, HEIC or PNG photo degrees clockwise from how it is shown
// now, by its orientation flag. It is relative, so calling it twice turns
// twice, and concurrent calls on one file must be serialized by the caller.
// A refusal is a *NotRotatableError.
func Rotate(path string, degrees int) error {
	s, err := inspect(path)
	if err != nil {
		return err
	}
	args, want := s.rotation(degrees)
	// A HEIC takes two writes, and irot, the one a viewer follows, goes last.
	// Make sure it can be written before the first.
	if s.heic() {
		if err := checkWritable(path); err != nil {
			return err
		}
	}
	var msg string
	if len(args) > 0 {
		msg = run(append(args, path))
	}
	var turnErr error
	if s.heic() && msg == "" {
		turnErr = turnIrotBoxes(path, degrees)
	}
	// Read back rather than trust the output: a caller told a finished
	// write failed would retry, and turn the picture twice; and exiftool
	// exits 0 when it changed nothing.
	got, err := readOrientation(path)
	if err == nil && got.ifd0 == want.ifd0 && got.primaryIrot == want.primaryIrot &&
		slices.Equal(got.irots, want.irots) {
		return nil
	}
	if turnErr != nil {
		return fmt.Errorf("turning the HEIC's rotation property: %w%s", turnErr, unreadableSuffix(path))
	}
	if msg != "" {
		return fmt.Errorf("%s%s", attributeTo(msg, path), unreadableSuffix(path))
	}
	if err != nil {
		return err
	}
	return errors.New("exiftool reported success but the orientation did not change")
}
