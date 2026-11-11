package server

// handleMovConvert and handleMovConvertSummary back a bulk/single-file
// "Convert to MP4" action for .mov and .mkv files (convert.LosslessSource):
// a lossless remux (video and
// audio stream-copied, never re-encoded — see convert.PlanLossless) that
// exists because internal/thumbembed found ffmpeg's "mov" muxer flavor
// cannot carry an embedded cover at all. Converting to .mp4 first is the
// escape hatch, and a stream copy costs the same tradeoff a user already
// pays converting by hand: the handful of Apple-only companion streams
// (spatial audio, opaque per-frame metadata, all reported by ffprobe as
// codec "none") that ffmpeg's MP4 muxer cannot represent do not survive.
// Tags, capture location and the star rating do — see
// internal/scan.ConvertMovFile's own doc comment for the mechanics.
//
// Modelled on handleRefresh/handleRefreshSummary line for line: the same
// selector resolution, the same libEditable-per-library gate, the same
// plan-then-apply shape. The one addition is per-file codec probing
// (convert.PlanLossless needs to know the codecs before it can decide),
// which refresh's plan never needed.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/convert"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

const (
	movConvertPlanned = "planned"
	movConvertBlocked = "blocked"
)

// movConvertItem is the plan (and preview) for one file: where it is, and
// whether it would actually be converted.
type movConvertItem struct {
	ID     string `json:"id"`
	Path   string `json:"path"` // path relative to the library
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type movConvertSummaryResp struct {
	Count   int              `json:"count"`   // files in the (capped) selection
	Planned int              `json:"planned"` // how many would actually convert
	Capped  bool             `json:"capped"`
	Items   []movConvertItem `json:"items"`
}

type movConvertResult struct {
	Requested int         `json:"requested"`
	Converted int         `json:"converted"`
	Skipped   []batchItem `json:"skipped"`
	Failed    []batchItem `json:"failed"`
}

// handleMovConvertSummary previews which selected files would convert,
// without touching the filesystem — including a real ffprobe of each
// .mov/.mkv candidate, since convert.PlanLossless needs the codecs to know
// whether it would refuse.
func (s *Server) handleMovConvertSummary(w http.ResponseWriter, r *http.Request) {
	files, capped, code, msg := s.resolveOrganize(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	items := s.buildMovConvertPlan(r.Context(), caller(r), files)
	planned := 0
	for _, it := range items {
		if it.Status == movConvertPlanned {
			planned++
		}
	}
	writeJSON(w, movConvertSummaryResp{
		Count:   len(files),
		Planned: planned,
		Capped:  capped,
		Items:   items,
	})
}

// handleMovConvert converts every "planned" file. A file that fails or is
// refused is reported without aborting the rest — a selection spanning
// several libraries, or one file with genuinely incompatible audio,
// should still make progress on everything else.
func (s *Server) handleMovConvert(w http.ResponseWriter, r *http.Request) {
	files, capped, code, msg := s.resolveOrganize(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	if capped {
		jsonError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("selection too large (over %d files) — narrow the filter", maxBatch))
		return
	}
	ctx := r.Context()
	items := s.buildMovConvertPlan(ctx, caller(r), files)

	libs := map[string]*config.Library{}
	libOf := func(libID string) *config.Library {
		if l, ok := libs[libID]; ok {
			return l
		}
		l, err := s.library(ctx, libID)
		if err != nil {
			l = nil
		}
		libs[libID] = l
		return l
	}

	res := movConvertResult{Requested: len(items), Skipped: []batchItem{}, Failed: []batchItem{}}
	for _, it := range items {
		if it.Status != movConvertPlanned {
			reason := it.Status
			if it.Reason != "" {
				reason = it.Reason
			}
			res.Skipped = append(res.Skipped, batchItem{Path: it.Path, Reason: reason})
			continue
		}
		f, ok := byID(files, it.ID)
		if !ok {
			continue
		}
		lib := libOf(f.Library)
		if lib == nil {
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: "unknown library"})
			continue
		}
		out, err := scan.ConvertMovFile(ctx, s.store, *lib, it.ID)
		if err != nil {
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: err.Error()})
			continue
		}
		switch out.Status {
		case "converted":
			res.Converted++
		case "skipped":
			res.Skipped = append(res.Skipped, batchItem{Path: it.Path, Reason: out.Reason})
		default: // "refused", "failed"
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: out.Reason})
		}
	}

	writeJSON(w, res)
}

// buildMovConvertPlan resolves each file's library once, checks it is a
// writable, editable .mov/.mkv, and probes its codecs against
// convert.PlanLossless to decide whether the conversion would actually be
// lossless. It performs no mutation — probing a file is a read.
func (s *Server) buildMovConvertPlan(ctx context.Context, id identity, files []db.File) []movConvertItem {
	type libState struct {
		lib    *config.Library
		reason string
	}
	cache := map[string]libState{}
	resolve := func(libID string) libState {
		if st, ok := cache[libID]; ok {
			return st
		}
		ok, reason := s.libEditable(ctx, id, libID)
		st := libState{reason: reason}
		if ok {
			if lib, err := s.library(ctx, libID); err == nil {
				st.lib = lib
			} else {
				st.reason = "unknown library"
			}
		}
		cache[libID] = st
		return st
	}

	items := make([]movConvertItem, 0, len(files))
	for _, f := range files {
		it := movConvertItem{ID: f.ID, Path: f.Path}
		st := resolve(f.Library)
		if st.lib == nil {
			it.Status, it.Reason = movConvertBlocked, st.reason
			items = append(items, it)
			continue
		}
		if !convert.LosslessSource(f.Path) {
			it.Status, it.Reason = movConvertBlocked, "not a .mov or .mkv file"
			items = append(items, it)
			continue
		}
		abs := filepath.Join(st.lib.Path, filepath.FromSlash(f.Path))
		dst := strings.TrimSuffix(abs, filepath.Ext(abs)) + ".mp4"
		if _, err := os.Stat(dst); err == nil {
			it.Status, it.Reason = movConvertBlocked, filepath.Base(dst)+" already exists"
			items = append(items, it)
			continue
		}
		tech, err := mediainfo.Probe(abs)
		if err != nil {
			it.Status, it.Reason = movConvertBlocked, "probe: "+err.Error()
			items = append(items, it)
			continue
		}
		plan := convert.PlanLossless(tech.VideoCodec, tech.AudioCodec).
			WithSubtitles(mediainfo.SubtitleCodecs(tech.Subtitles)).
			WithAudioStreams(tech.AudioCodecs)
		if !plan.OK() {
			it.Status, it.Reason = movConvertBlocked, plan.Refusal
			items = append(items, it)
			continue
		}
		it.Status = movConvertPlanned
		it.Reason = plan.Notes(tech.Streams, tech.AudioCodec)
		items = append(items, it)
	}
	return items
}

// byID finds f.ID == id among files — files is at most maxBatch+1 long,
// so a linear scan costs nothing worth indexing for.
func byID(files []db.File, id string) (db.File, bool) {
	for _, f := range files {
		if f.ID == id {
			return f, true
		}
	}
	return db.File{}, false
}
