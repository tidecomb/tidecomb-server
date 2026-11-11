// Server-level video encoding profiles: admin CRUD over a short list of
// named, validated recipes for re-encoding a video on purpose. Applying
// one to a file is stage 5, not here — this is only the definitions.
package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
)

// encodingProfileInfo is the wire shape of a stored profile.
// db.EncodingProfile deliberately carries no json tags — the same split
// db.Collection/collectionInfo already establish — so a bare
// db.EncodingProfile serialized directly renders capitalized Go field
// names ("ID", "Quality", …) that json.Unmarshal only appears to survive
// because Go's own decoder matches field names case-insensitively; a
// strictly-cased TypeScript client reading real lowercase keys does not
// get that grace. ⚠️ Found while building stage 5's own web client, not by
// any Go test: every existing encodingprofiles_test.go check round-trips
// through the same untagged db.EncodingProfile on both ends, which cannot
// see the mismatch — only a client with real field-name casing can. This
// struct is that boundary; every handler below returns it instead of the
// storage type directly.
type encodingProfileInfo struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Codec string `json:"codec"`
	// CRF is the raw constant-rate-factor number ffmpeg's -crf takes,
	// stored directly rather than resolved from a named level — the encode
	// UI overhaul tracker item (2026-09-22) retired the old low/medium/high
	// enum after a real user directly asked for finer control ("I couldn't
	// set q30 or q32 as easily if I wanted to"). An x265 CRF is still not
	// an x264 CRF (see encodeprofile's own package doc), so the number
	// alone does not say what it sounds like across codecs — but there is
	// no second, enum-vs-resolved value to show separately any more, which
	// is why this single field replaces both the old "quality" name and
	// the old server-computed "crf" echo.
	CRF          int    `json:"crf"`
	AudioBitrate string `json:"audio_bitrate"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

func encodingProfileInfoFrom(p db.EncodingProfile) encodingProfileInfo {
	return encodingProfileInfo{
		ID: p.ID, Name: p.Name, Codec: p.Codec, CRF: p.CRF, AudioBitrate: p.AudioBitrate,
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
}

// encodingProfileFields validates a profile's caller-supplied name, codec,
// CRF and audio bitrate together, shared by create and update so the two
// can never drift on what a valid profile looks like.
func encodingProfileFields(name, codec string, crf int, audioBitrate string) (
	string, encodeprofile.Codec, int, encodeprofile.AudioBitrate, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", "", 0, "", errors.New("name is required")
	}
	c, err := encodeprofile.ParseCodec(codec)
	if err != nil {
		return "", "", 0, "", err
	}
	if err := encodeprofile.ValidateCRF(crf); err != nil {
		return "", "", 0, "", err
	}
	ab, err := encodeprofile.ParseAudioBitrate(audioBitrate)
	if err != nil {
		return "", "", 0, "", err
	}
	return name, c, crf, ab, nil
}

// handleEncodingProfilesList returns every profile. Readable by any
// authenticated caller, like settingsView — seeing the available recipes
// reveals nothing, only changing them is admin-only.
func (s *Server) handleEncodingProfilesList(w http.ResponseWriter, r *http.Request) {
	profiles, err := s.store.ListEncodingProfiles(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	infos := make([]encodingProfileInfo, len(profiles))
	for i, p := range profiles {
		infos[i] = encodingProfileInfoFrom(p)
	}
	writeJSON(w, map[string]any{"profiles": infos})
}

// encodingProfileCreateReq is the POST body. Codec/AudioBitrate are plain
// strings and CRF a plain int, not their encodeprofile types — the wire
// format is untyped JSON, and encodingProfileFields is where a caller's
// value first has to prove it is one of the validated values.
type encodingProfileCreateReq struct {
	Name         string `json:"name"`
	Codec        string `json:"codec"`
	CRF          int    `json:"crf"`
	AudioBitrate string `json:"audio_bitrate"`
}

// handleEncodingProfileCreate creates a new profile.
func (s *Server) handleEncodingProfileCreate(w http.ResponseWriter, r *http.Request) {
	var req encodingProfileCreateReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	name, c, crf, ab, err := encodingProfileFields(req.Name, req.Codec, req.CRF, req.AudioBitrate)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := time.Now().Unix()
	p := db.EncodingProfile{
		Name: name, Codec: string(c), CRF: crf, AudioBitrate: string(ab),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.CreateEncodingProfile(r.Context(), &p); err != nil {
		if errors.Is(err, db.ErrDuplicateProfileName) {
			jsonError(w, http.StatusConflict, err.Error())
			return
		}
		s.internalError(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, encodingProfileInfoFrom(p))
}

// encodingProfilePatch is the PATCH body: a nil field is left unchanged,
// matching settingsPatch/collections' own PATCH convention.
type encodingProfilePatch struct {
	Name         *string `json:"name"`
	Codec        *string `json:"codec"`
	CRF          *int    `json:"crf"`
	AudioBitrate *string `json:"audio_bitrate"`
}

// handleEncodingProfileUpdate edits an existing profile in place.
func (s *Server) handleEncodingProfileUpdate(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.GetEncodingProfile(r.Context(), r.PathValue("id"))
	if err != nil {
		jsonError(w, http.StatusNotFound, "encoding profile not found")
		return
	}
	var patch encodingProfilePatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&patch); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	name, codec, crf, audioBitrate := p.Name, p.Codec, p.CRF, p.AudioBitrate
	if patch.Name != nil {
		name = *patch.Name
	}
	if patch.Codec != nil {
		codec = *patch.Codec
	}
	if patch.CRF != nil {
		crf = *patch.CRF
	}
	if patch.AudioBitrate != nil {
		audioBitrate = *patch.AudioBitrate
	}
	validName, c, validCRF, ab, err := encodingProfileFields(name, codec, crf, audioBitrate)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	p.Name, p.Codec, p.CRF, p.AudioBitrate = validName, string(c), validCRF, string(ab)
	p.UpdatedAt = time.Now().Unix()
	if err := s.store.SaveEncodingProfile(r.Context(), p); err != nil {
		if errors.Is(err, db.ErrDuplicateProfileName) {
			jsonError(w, http.StatusConflict, err.Error())
			return
		}
		s.internalError(w, err)
		return
	}
	writeJSON(w, encodingProfileInfoFrom(*p))
}

// handleEncodingProfileDelete removes a profile. A profile that was the
// stored default is cleared from that setting in the same request, rather
// than left pointing at an id nothing resolves to — the same "a deleted
// thing cannot stay anyone's default" rule a deleted collection's grants
// already follow.
func (s *Server) handleEncodingProfileDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetEncodingProfile(r.Context(), id); err != nil {
		jsonError(w, http.StatusNotFound, "encoding profile not found")
		return
	}
	if err := s.store.DeleteEncodingProfile(r.Context(), id); err != nil {
		s.internalError(w, err)
		return
	}
	if cur, err := s.store.DefaultEncodingProfile(r.Context()); err == nil && cur == id {
		if err := s.store.SetDefaultEncodingProfile(r.Context(), ""); err != nil {
			s.internalError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
