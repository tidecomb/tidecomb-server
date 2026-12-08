package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // registered so image.DecodeConfig can sniff an upload
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// maxArtworkBytes caps an uploaded picture. Embedded in every track of an album
// it multiplies, so the cap is generous for any real cover and refuses a
// careless one. The body limit (bodylimit.go) enforces it before the handler
// runs; the handler re-checks because a chunked body has no declared length.
const maxArtworkBytes = 10 << 20

// maxArtworkEdge bounds the picture's long edge in pixels, the same ceiling
// the Inspect view uses (fullMaxEdge): past it a browser may not decode it.
const maxArtworkEdge = 6000

// handleArtworkSet embeds the request body, a JPEG or PNG, as an audio file's
// artwork. TC-0187 stage 6: the one way a picture gets INTO a file, so a
// separate tool (a tagger, a script) can set artwork through the API.
//
// Tidecomb otherwise never generates, chooses, resizes or re-encodes a
// picture, and fetches one only through online artwork lookup, off by
// default (TC-0228), which embeds through the same core (embedCover). The
// bytes sent are the bytes embedded, and they are sniffed by content, never
// by Content-Type or a file name.
//
// Only a file with at most ONE picture is written: kid3's `set picture`
// replaces the first picture whatever its type (see tagwrite.WriteCover), so on
// a file with a front and a back cover it would replace the wrong one. Such a
// file is a 409, unchanged.
//
// Gate order mirrors handleThumbnailPick, with the cheap refusals first and the
// body read only once the file is known to be writable in kind and format.
func (s *Server) handleArtworkSet(w http.ResponseWriter, r *http.Request) {
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	t, e := s.writeAccess(r.Context(), caller(r), f)
	if e == nil {
		e = coverKind(t)
	}
	if e != nil {
		s.fail(w, e)
		return
	}

	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxArtworkBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			jsonError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("the picture is over %d MiB", maxArtworkBytes>>20))
			return
		}
		jsonError(w, http.StatusBadRequest, "could not read the request body")
		return
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	// The format is checked by name, not by "a decoder recognised it": any
	// package linked into the binary may register another (GIF, WebP), and
	// only these two are embedded.
	if errors.Is(err, image.ErrFormat) || (err == nil && format != "jpeg" && format != "png") {
		jsonError(w, http.StatusUnsupportedMediaType, "the body is not a JPEG or PNG picture")
		return
	}
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		jsonError(w, http.StatusBadRequest, "the picture cannot be read")
		return
	}
	if max(cfg.Width, cfg.Height) > maxArtworkEdge {
		jsonError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("the picture is %dx%d; its long edge may be at most %d pixels", cfg.Width, cfg.Height, maxArtworkEdge))
		return
	}

	if e := s.coverWritable(t); e != nil {
		s.fail(w, e)
		return
	}
	if e := s.embedCover(r.Context(), t, coverPicture{data, format, cfg.Width, cfg.Height}); e != nil {
		s.fail(w, e)
		return
	}
	results, _, err := search.Run(r.Context(), s.store, search.Query{ID: f.ID})
	if err == nil && len(results) > 0 {
		writeJSON(w, results[0])
		return
	}
	writeJSON(w, f)
}

// coverKind is the cheap half of the artwork gate, decided from the record
// alone: an audio file, in a format kid3 can embed a picture in, with kid3
// installed.
func coverKind(t *writeTarget) *apiError {
	if t.kind != config.MediaTypeAudio {
		return refuse(http.StatusBadRequest, "artwork can be set on audio files only")
	}
	if !tagwrite.CoverSupported(t.f.Path) {
		return refuse(http.StatusUnsupportedMediaType,
			"artwork can be written to mp3, m4a, m4b and flac files; "+filepath.Ext(t.f.Path)+" is not supported")
	}
	if !tagwrite.Available() {
		return refuse(http.StatusServiceUnavailable, "kid3-cli is not available on the server")
	}
	return nil
}

// coverWritable is the rest of the artwork gate, which touches the disk:
// the mount (offline, trash, writable) and the two-picture refusal. A lookup
// calls it before it downloads a picture or writes any field, so a file that
// would refuse the picture is left entirely alone.
func (s *Server) coverWritable(t *writeTarget) *apiError {
	if e := s.mount(t); e != nil {
		return e
	}
	// How many pictures the file carries now decides whether kid3 can replace
	// the right one. Read from the file, not the index: the index only knows
	// whether there is any.
	tech, err := mediainfo.Probe(t.abs)
	if err != nil {
		return refuse(http.StatusUnprocessableEntity, "the file cannot be read: "+err.Error())
	}
	if n := coverCount(tech); n > 1 {
		return refuse(http.StatusConflict, fmt.Sprintf(
			"this file carries %d pictures; artwork is only set on a file with at most one, "+
				"because Tidecomb cannot tell which one to replace", n))
	}
	return nil
}

// coverPicture is a picture already checked by its caller: JPEG or PNG by
// content ("jpeg"/"png", image.DecodeConfig's names), within the limits.
type coverPicture struct {
	data          []byte
	format        string
	width, height int
}

// embedCover writes pic into the file as its only picture and re-indexes
// it. The caller has passed coverKind and coverWritable on t (coverWritable
// sets t.abs). It is the core of handleArtworkSet and the way online
// artwork lookup embeds a cover (TC-0228).
func (s *Server) embedCover(ctx context.Context, t *writeTarget, pic coverPicture) *apiError {
	f := t.f
	// The picture goes to a file the server names: its path is the one thing
	// that lands inside kid3's command string.
	dir := s.thumbDir
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return internalErr(err)
	}
	ext := ".jpg"
	if pic.format == "png" {
		ext = ".png"
	}
	img, err := os.CreateTemp(dir, ".tcart-*"+ext)
	if err != nil {
		return internalErr(err)
	}
	defer os.Remove(img.Name())
	_, werr := img.Write(pic.data)
	if cerr := img.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return internalErr(werr)
	}

	// Runs on the tagged copy, before it replaces the original: kid3 exits 0
	// and prints nothing even when it wrote nothing, so the only proof is to
	// look. Exactly one picture, and it is the one that was sent.
	verify := func(tmp string) error {
		tech, err := mediainfo.Probe(tmp)
		if err != nil {
			return fmt.Errorf("artwork write could not be read back: %w", err)
		}
		pics := coverStreams(tech)
		if len(pics) != 1 || pics[0].Width != pic.width || pics[0].Height != pic.height {
			return fmt.Errorf("artwork write did not take effect: the file now carries %d picture(s), not the one sent", len(pics))
		}
		return nil
	}
	if err := s.timeTagWrite(f.Library, func() (tagwrite.Route, error) {
		return tagwrite.WriteCover(t.abs, img.Name(), verify)
	}); err != nil {
		s.report(ctx, telemetry.Signal{
			Event: writeEvent(err), Library: f.Library, FileID: f.ID,
			Path: f.Path, Detail: "setting artwork", Err: err,
		})
		return refuse(http.StatusUnprocessableEntity, err.Error())
	}
	return s.reindexAfterWrite(ctx, t, "reindexing after setting artwork")
}

// coverStreams are the attached pictures a probe found, in file order.
func coverStreams(t *mediainfo.Tech) []mediainfo.Stream {
	var out []mediainfo.Stream
	for _, st := range t.Streams {
		if st.Cover {
			out = append(out, st)
		}
	}
	return out
}

func coverCount(t *mediainfo.Tech) int { return len(coverStreams(t)) }
