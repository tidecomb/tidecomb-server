package thumbembed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// writeCovers makes covers the pictures in abs's cover tag, in order: as
// many as it has, or one for a file with none. fixup, when set, runs on the
// tagged copy before that replaces the file.
//
// ⚠️ Through kid3, never an ffmpeg remux. A cover is one tag, and a remux
// writes the whole container again from the parts ffmpeg knows: measured on
// FFmpeg 9.1, it loses freeform tags, camera make and model, description,
// tempo, sort names, XMP and the rating, rounds the location, blanks creation
// dates unless told otherwise, and adds a dead copy of the chapter track.
func writeCovers(abs string, covers [][]byte, fixup func(tmp string) error) error {
	// kid3 is handed paths inside a command string, so they are the server's
	// own names and not in the library.
	dir, err := os.MkdirTemp("", "tidecomb-cover-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	var paths []string
	for i, c := range covers {
		p := filepath.Join(dir, fmt.Sprint(i)+coverExt(c))
		if err := os.WriteFile(p, c, 0o600); err != nil {
			return err
		}
		paths = append(paths, p)
	}
	_, err = tagwrite.WriteCovers(abs, paths, func(tmp string) error {
		// kid3 exits 0 even when it wrote nothing.
		got, err := mp4tags.Covers(tmp)
		if err != nil {
			return fmt.Errorf("reading the new cover back: %w", err)
		}
		if len(got) != len(covers) {
			return fmt.Errorf("the file holds %d covers after the write, want %d", len(got), len(covers))
		}
		for i := range got {
			if !bytes.Equal(got[i], covers[i]) {
				return errors.New("the new cover did not read back as written")
			}
		}
		if fixup != nil {
			return fixup(tmp)
		}
		return nil
	})
	return err
}

func coverExt(b []byte) string {
	if bytes.HasPrefix(b, []byte("\x89PNG")) {
		return ".png"
	}
	return ".jpg"
}

// turnFilter shows a picture the given degrees further clockwise.
var turnFilter = map[int]string{90: "transpose=1", -90: "transpose=2", 180: "hflip,vflip"}

// TurnCovers turns every cover embedded in abs degrees clockwise (90, -90 or
// 180), which keeps the frame and crop someone picked. fixup is part of the
// same commit: a failure in either leaves the file untouched.
func TurnCovers(ctx context.Context, abs string, degrees int, fixup func(tmp string) error) error {
	if !Supported(abs) {
		return fmt.Errorf("%w: %s", ErrUnsupportedContainer, filepath.Ext(abs))
	}
	filter, ok := turnFilter[degrees]
	if !ok {
		return fmt.Errorf("cannot turn a cover by %d degrees", degrees)
	}
	covers, err := mp4tags.Covers(abs)
	if err != nil {
		return err
	}
	for i, c := range covers {
		codec := []string{"-c:v", "mjpeg", "-q:v", "2"}
		if coverExt(c) == ".png" {
			codec = []string{"-c:v", "png"}
		}
		args := append([]string{"-v", "error", "-i", "pipe:0", "-frames:v", "1", "-vf", filter}, codec...)
		cmd := exec.CommandContext(ctx, "ffmpeg", append(args, "-f", "image2pipe", "pipe:1")...)
		var out, msg bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(c), &out, &msg
		if err := cmd.Run(); err != nil || out.Len() == 0 {
			return fmt.Errorf("turning the cover: %v: %s", err, bytes.TrimSpace(msg.Bytes()))
		}
		covers[i] = out.Bytes()
	}
	return writeCovers(abs, covers, fixup)
}
