package artlookup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // register decoders for DecodeConfig
	_ "image/png"
	"net/http"
)

// The picture limits match what the server's artwork write accepts, so a
// cover is refused here, before any file is touched, rather than half way
// through applying it.
const (
	MaxBytes = 10 << 20
	MaxEdge  = 6000
	MinEdge  = 200 // smaller than this is a thumbnail, not a cover
)

// Picture is a checked image. Data is exactly what was downloaded: it is
// never re-encoded, and it is what gets embedded.
type Picture struct {
	Data          []byte
	ContentType   string // image/jpeg or image/png
	Width, Height int
}

// ErrBadPicture is matched (errors.Is) by every refusal CheckPicture makes:
// the picture itself is unusable, as opposed to the download failing.
var ErrBadPicture = errors.New("picture refused")

// CheckPicture validates bytes already in hand: JPEG or PNG by content (and
// decoding as that format), at most MaxBytes and MaxEdge, at least MinEdge.
func CheckPicture(data []byte) (Picture, error) {
	if len(data) > MaxBytes {
		return Picture{}, fmt.Errorf("%w: picture is over %d bytes", ErrBadPicture, MaxBytes)
	}
	ct := http.DetectContentType(data)
	if ct != "image/jpeg" && ct != "image/png" {
		return Picture{}, fmt.Errorf("%w: picture is %s, not JPEG or PNG", ErrBadPicture, ct)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return Picture{}, fmt.Errorf("%w: picture cannot be read: %w", ErrBadPicture, err)
	}
	if "image/"+format != ct {
		return Picture{}, fmt.Errorf("%w: picture content is %s but decodes as %s", ErrBadPicture, ct, format)
	}
	edge := max(cfg.Width, cfg.Height)
	if edge > MaxEdge {
		return Picture{}, fmt.Errorf("%w: picture is %dx%d, over %d px", ErrBadPicture, cfg.Width, cfg.Height, MaxEdge)
	}
	if edge < MinEdge {
		return Picture{}, fmt.Errorf("%w: picture is only %dx%d", ErrBadPicture, cfg.Width, cfg.Height)
	}
	return Picture{Data: data, ContentType: ct, Width: cfg.Width, Height: cfg.Height}, nil
}

// Picture downloads a candidate's ImageURL (through the allow-list, like
// every request) and checks it.
func (c *Client) Picture(ctx context.Context, imageURL string) (Picture, error) {
	data, err := c.get(ctx, imageURL, "image/jpeg, image/png", MaxBytes+1)
	if err == errNotFound {
		return Picture{}, fmt.Errorf("picture not found")
	}
	if err != nil {
		return Picture{}, err
	}
	return CheckPicture(data)
}
