package server

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/remux"
)

// subtitleFormats maps the ?format= query value to what handleSubtitles
// needs: ffmpeg's codec/muxer name (the two share it for both webvtt and
// srt), the Content-Type to serve it as, and the file extension a
// download gets named with.
var subtitleFormats = map[string]struct {
	codec, contentType, ext string
}{
	"vtt": {"webvtt", "text/vtt", "vtt"},
	"srt": {"srt", "application/x-subrip", "srt"},
}

// handleSubtitles extracts one subtitle track — whichever mov_text track
// the file carries, whether this server's own transcription wrote it or
// a user supplied it — as WebVTT or SRT. The reverse of what
// internal/subwrite writes, and the one thing this app has never needed
// to read back out until now.
//
// Read-only, so unlike handleTranscribe this takes no scan/convert/batch
// interlock: nothing here rewrites the file, so there is no concurrent-
// writer hazard to guard against — only the ordinary "is the file even
// reachable" check every read endpoint already makes.
//
// ?track= selects by index — the ordinal position db.SubtitleTrack.Index
// already carries, matching ffmpeg's own "-map 0:s:N". Omitted, it
// prefers the track this server wrote (Ours), falling back to index 0
// for a file whose only subtitle is a foreign one. ?format= is "vtt"
// (default — what a player's <track> needs) or "srt" (what "download it
// to read" wants). ?download=1 serves it as an attachment instead of
// inline.
//
// A bitmap track (PGS, VobSub, …) is refused with 415 rather than
// shelled to ffmpeg and left to fail as a 500 — see
// mediainfo.IsBitmapSubtitleCodec.
func (s *Server) handleSubtitles(w http.ResponseWriter, r *http.Request) {
	rec := s.fileByID(w, r)
	if rec == nil {
		return
	}
	lib, err := s.library(r.Context(), rec.Library)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if fileKind(rec, lib) == config.MediaTypePhoto {
		jsonError(w, http.StatusBadRequest, "photos have no subtitle tracks")
		return
	}
	tracks := rec.Subtitles
	if len(tracks) == 0 {
		jsonError(w, http.StatusNotFound, "this file has no subtitle tracks")
		return
	}

	format := r.URL.Query().Get("format")
	if format == "" {
		format = "vtt"
	}
	spec, ok := subtitleFormats[format]
	if !ok {
		jsonError(w, http.StatusBadRequest, "format must be vtt or srt")
		return
	}

	var track int
	if v := r.URL.Query().Get("track"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n >= len(tracks) {
			jsonError(w, http.StatusBadRequest, "track is out of range for this file")
			return
		}
		track = n
	} else {
		// Prefer the track this server wrote — the one a user actually
		// asked for by pressing Transcribe — falling back to the first
		// track for a file whose only subtitle is a foreign one.
		for _, t := range tracks {
			if t.Ours {
				track = t.Index
				break
			}
		}
	}

	// Refuse a bitmap track (PGS, VobSub, …) before shelling ffmpeg: it
	// has no encoder for one, so the shell-out would fail and this
	// handler would return 500 for a request that was never going to
	// succeed (finding 3). Classified from the persisted Codec rather
	// than a stored Bitmap flag, so this stays correct even against a
	// record the JSON never got a chance to carry Bitmap on.
	if codec := tracks[track].Codec; mediainfo.IsBitmapSubtitleCodec(codec) {
		jsonError(w, http.StatusUnsupportedMediaType,
			fmt.Sprintf("subtitle track %d is %s, a bitmap format with no text form", track, codec))
		return
	}

	abs, err := s.absPath(r.Context(), rec)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if _, err := os.Stat(abs); err != nil {
		jsonError(w, http.StatusNotFound, "media file not available (library unmounted?)")
		return
	}

	// Buffered rather than streamed straight to w the way serveCappedAudio
	// streams audio: a transcript's VTT/SRT is at most tens of KB and the
	// mov_text -> text conversion is a metadata-only stream copy, no
	// re-encode — sub-second even for a feature-length file — so
	// buffering costs nothing and buys a correct Content-Length and an
	// atomic response instead of one that can die half-sent.
	// ffmpeg still demuxes the whole container to reach one track, so the
	// extraction takes a render slot (rendergate.go).
	release, err := s.renders.acquire(r.Context(), gateKey(caller(r)), renderWait)
	if err != nil {
		renderBusy(w, err)
		return
	}
	var buf bytes.Buffer
	err = remux.Stream(r.Context(), remux.StreamSpec{
		Src:    abs,
		Label:  "subtitle extract",
		Args:   []string{"-map", fmt.Sprintf("0:s:%d", track), "-c:s", spec.codec},
		Format: spec.codec,
		Out:    &buf,
	})
	release()
	if err != nil {
		// The persisted track list is advisory, not authoritative: if the
		// file changed outside tidecomb since its last scan and now genuinely
		// has fewer subtitle streams than recorded, ffmpeg fails to map
		// one that no longer exists rather than silently substituting
		// another — report, don't guess.
		jsonError(w, http.StatusInternalServerError, "extracting subtitle track: "+err.Error())
		return
	}

	if r.URL.Query().Get("download") != "" {
		name := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs)) + "." + spec.ext
		w.Header().Set("Content-Disposition", attachment(name))
	}
	w.Header().Set("Content-Type", spec.contentType)
	w.Write(buf.Bytes())
}
