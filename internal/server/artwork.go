package server

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // registered so image.DecodeConfig can sniff an upload
	_ "image/png"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/scan"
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
// Tidecomb stays a reader of artwork in every other respect: it never fetches,
// generates, chooses, resizes or re-encodes a picture. The bytes sent are the
// bytes embedded, and they are sniffed by content, never by Content-Type or a
// file name.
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
	if !caller(r).canWrite(f.Library) {
		jsonError(w, http.StatusForbidden, "write access required")
		return
	}
	lib, err := s.library(r.Context(), f.Library)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if fileKind(f, lib) != config.MediaTypeAudio {
		jsonError(w, http.StatusBadRequest, "artwork can be set on audio files only")
		return
	}
	if !tagwrite.CoverSupported(f.Path) {
		jsonError(w, http.StatusUnsupportedMediaType,
			"artwork can be written to mp3, m4a, m4b and flac files; "+filepath.Ext(f.Path)+" is not supported")
		return
	}
	if !tagwrite.Available() {
		jsonError(w, http.StatusServiceUnavailable, "kid3-cli is not available on the server")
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

	abs, err := s.absPath(r.Context(), f)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if !pathWritable(lib.Path) {
		jsonError(w, http.StatusConflict,
			"library is not writable by the server: mount it read-write and run the container as a user that owns the media files")
		return
	}

	// How many pictures the file carries now decides whether kid3 can replace
	// the right one. Read from the file, not the index: the index only knows
	// whether there is any.
	tech, err := mediainfo.Probe(abs)
	if err != nil {
		jsonError(w, http.StatusUnprocessableEntity, "the file cannot be read: "+err.Error())
		return
	}
	if n := coverCount(tech); n > 1 {
		jsonError(w, http.StatusConflict, fmt.Sprintf(
			"this file carries %d pictures; artwork is only set on a file with at most one, "+
				"because Tidecomb cannot tell which one to replace", n))
		return
	}

	// The picture goes to a file the server names: its path is the one thing
	// that lands inside kid3's command string.
	dir := s.thumbDir
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.internalError(w, err)
		return
	}
	ext := ".jpg"
	if format == "png" {
		ext = ".png"
	}
	img, err := os.CreateTemp(dir, ".tcart-*"+ext)
	if err != nil {
		s.internalError(w, err)
		return
	}
	defer os.Remove(img.Name())
	_, werr := img.Write(data)
	if cerr := img.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		s.internalError(w, werr)
		return
	}

	// Runs on the tagged copy, before it replaces the original: kid3 exits 0
	// and prints nothing even when it wrote nothing, so the only proof is to
	// look. Exactly one picture, and it is the one that was sent.
	verify := func(tmp string) error {
		t, err := mediainfo.Probe(tmp)
		if err != nil {
			return fmt.Errorf("artwork write could not be read back: %w", err)
		}
		pics := coverStreams(t)
		if len(pics) != 1 || pics[0].Width != cfg.Width || pics[0].Height != cfg.Height {
			return fmt.Errorf("artwork write did not take effect: the file now carries %d picture(s), not the one sent", len(pics))
		}
		return nil
	}
	if err := s.timeTagWrite(f.Library, func() (tagwrite.Route, error) {
		return tagwrite.WriteCover(abs, img.Name(), verify)
	}); err != nil {
		s.report(r.Context(), telemetry.Signal{
			Event: writeEvent(err), Library: f.Library, FileID: f.ID,
			Path: f.Path, Detail: "setting artwork", Err: err,
		})
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	if _, _, err := scan.RefreshFile(r.Context(), s.store, *lib, f.ID); err != nil {
		slog.ErrorContext(r.Context(), "reindexing after setting artwork",
			"library", f.Library, "path", f.Path, "err", err)
		jsonError(w, http.StatusInternalServerError, "file written but reindex failed: "+err.Error())
		return
	}
	results, _, err := search.Run(r.Context(), s.store, search.Query{ID: f.ID})
	if err == nil && len(results) > 0 {
		writeJSON(w, results[0])
		return
	}
	writeJSON(w, f)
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
