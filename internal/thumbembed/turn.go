package thumbembed

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// turnFilter shows a picture the given degrees further clockwise.
var turnFilter = map[int]string{90: "transpose=1", -90: "transpose=2", 180: "hflip,vflip"}

// TurnOptions describes one TurnCovers write.
type TurnOptions struct {
	// Degrees clockwise: 90, -90 or 180.
	Degrees int
	// ChapterTracks are the track ids to leave out, because ffmpeg writes the
	// chapters again (mp4tags.Turn.ChapterTracks).
	ChapterTracks []uint32
	// Fixup runs on the finished copy before it replaces the file, after the
	// tags are back.
	Fixup func(tmp string) error
}

// TurnCovers rewrites abs with every embedded cover turned, which keeps the
// frame and crop someone picked. Only the covers are re-encoded. The remux and
// opts.Fixup are one commit, so a failure in either leaves the original
// untouched. tech is a probe of abs.
func TurnCovers(ctx context.Context, abs string, tech *mediainfo.Tech, opts TurnOptions) error {
	if !Supported(abs) {
		return fmt.Errorf("%w: %s", ErrUnsupportedContainer, filepath.Ext(abs))
	}
	filter, ok := turnFilter[opts.Degrees]
	if !ok {
		return fmt.Errorf("cannot turn a cover by %d degrees", opts.Degrees)
	}

	// -map_metadata 0, though it is ffmpeg's default input: only when it is
	// asked for does ffmpeg keep the creation dates.
	maps := []string{"-map", "0"}
	var images, added []string
	covers := CoverStreams(tech)
	for i, stream := range covers {
		codec, ext, quality := "mjpeg", ".jpg", []string{"-q:v", "2"}
		if tech.Streams[stream].Codec == "png" {
			codec, ext, quality = "png", ".png", nil
		}
		tmp, err := os.CreateTemp(filepath.Dir(abs), ".thumbembed-*"+ext)
		if err != nil {
			return err
		}
		tmp.Close()
		defer os.Remove(tmp.Name())
		args := []string{"-v", "error", "-i", abs, "-map", fmt.Sprintf("0:%d", stream),
			"-frames:v", "1", "-vf", filter, "-c:v", codec}
		args = append(args, quality...)
		args = append(args, "-y", "-f", "image2", "-update", "1", tmp.Name())
		if out, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("turning the cover: %v: %s", err, out)
		}
		images = append(images, tmp.Name())
		maps = append(maps, "-map", fmt.Sprintf("-0:%d", stream))
		// The kept video streams come first, then the covers in order (see
		// vIndex in Apply).
		added = append(added, "-map", fmt.Sprint(i+1),
			fmt.Sprintf("-disposition:v:%d", tech.VideoStreamCount-len(covers)+i), "attached_pic")
	}
	for _, id := range opts.ChapterTracks {
		maps = append(maps, "-map", fmt.Sprintf("-0:i:%d", id))
	}
	args := append(maps, added...)
	args = append(args, "-map_metadata", "0", "-c", "copy", "-movflags", "+faststart")

	return remux.Run(ctx, remux.Spec{
		Src:    abs,
		Label:  "cover rotation",
		Prefix: "thumbembed",
		Inputs: images,
		Args:   args,
		Fixup: func(tmp string) error {
			got, err := mediainfo.Probe(tmp)
			if err != nil {
				return fmt.Errorf("probing the turned copy: %w", err)
			}
			// ffmpeg exits 0 after leaving a stream or chapter out.
			if n := len(CoverStreams(got)); n != len(covers) || len(got.Streams) != len(tech.Streams) ||
				len(got.Chapters) != len(tech.Chapters) {
				return errors.New("the turned copy does not hold everything the file does")
			}
			if err := restoreTags(abs, tmp); err != nil {
				return err
			}
			if opts.Fixup != nil {
				return opts.Fixup(tmp)
			}
			return nil
		},
	})
}

// CoverStreams is the stream index of every embedded cover.
func CoverStreams(tech *mediainfo.Tech) []int {
	var out []int
	for i, s := range tech.Streams {
		if s.Cover {
			out = append(out, i)
		}
	}
	return out
}

// restoreTags puts back the tags ffmpeg does not write, the star rating and
// every freeform tag, and checks that tmp then reads as src does.
func restoreTags(src, tmp string) error {
	want, err := mp4tags.ParseFile(src)
	if err != nil {
		return err
	}
	freeform, err := mp4tags.FreeformTags(src)
	if err != nil {
		return err
	}
	got, err := mp4tags.ParseFile(tmp)
	if err != nil {
		return err
	}
	frames := [][2]string{{"rating", want.Rating}}
	for _, t := range []struct{ frame, want, got string }{
		{"title", want.Title, got.Title},
		{"artist", want.Artist, got.Artist},
		{"album", want.Album, got.Album},
		{"album artist", want.AlbumArtist, got.AlbumArtist},
		{"genre", want.Genre, got.Genre},
		{"comment", want.Comment, got.Comment},
		{"date", want.Date, got.Date},
	} {
		if t.want != t.got {
			frames = append(frames, [2]string{t.frame, t.want})
		}
	}
	for _, t := range freeform {
		// ffmpeg moves freeform keywords to the keyw atom.
		if got.Keywords == want.Keywords && want.Freeform["KEYWORDS"] == t.Value {
			continue
		}
		frames = append(frames, [2]string{t.Name, t.Value})
	}
	if err := tagwrite.ApplyRaw(tmp, frames); err != nil {
		return fmt.Errorf("restoring tags after the remux: %w", err)
	}

	if got, err = mp4tags.ParseFile(tmp); err != nil {
		return err
	}
	lost := func(name string) error {
		return fmt.Errorf("rotating this video would lose its %s tag, so it was left as it is", name)
	}
	for _, t := range []struct{ name, want, got string }{
		{"title", want.Title, got.Title},
		{"artist", want.Artist, got.Artist},
		{"album", want.Album, got.Album},
		{"album artist", want.AlbumArtist, got.AlbumArtist},
		{"genre", want.Genre, got.Genre},
		{"comment", want.Comment, got.Comment},
		{"date", want.Date, got.Date},
		{"rating", want.Rating, got.Rating},
		{"keywords", want.Keywords, got.Keywords},
	} {
		if t.want != t.got {
			return lost(t.name)
		}
	}
	for name, v := range want.Freeform {
		if name != "KEYWORDS" && got.Freeform[name] != v {
			return lost(name)
		}
	}
	return nil
}
