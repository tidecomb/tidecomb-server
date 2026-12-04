package server

import (
	"net/http"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/layout"
)

// structureExample is one sample file and where a library's structure
// would put it.
type structureExample struct {
	Label string `json:"label"`
	Path  string `json:"path"`
	// ViaInbox is true when the file lands in the inbox rather than under the
	// structure: the structure is empty, or the file lacks a tag it needs.
	ViaInbox bool `json:"via_inbox"`
}

// structureSample is a made-up file of one kind, tagged as a typical file of
// that kind would be.
type structureSample struct {
	label  string
	fields layout.Fields
}

// structureSamples are the dummy files the preview places. Generic values
// only: they appear in the dashboard as the example of a layout.
var structureSamples = map[config.MediaType]structureSample{
	config.MediaTypePhoto: {"A photo", layout.Fields{
		Date: "2024-07-15", Rating: -1, Base: "IMG_1234", Ext: ".jpg",
	}},
	config.MediaTypeVideo: {"A video", layout.Fields{
		Title: "Title", Artist: "Artist", Genre: "Comedy", Date: "2024-07-15",
		Rating: 4, Base: "clip", Ext: ".mp4",
	}},
	config.MediaTypeAudio: {"A track", layout.Fields{
		Title: "Title", Artist: "Artist", AlbumArtist: "Artist", Album: "Album",
		Genre: "Rock", Date: "2019", Track: 1, Rating: -1, Base: "track", Ext: ".m4a",
	}},
}

// previewKinds orders the kinds a library type holds for the preview. A
// mixed library leads with photo, since its default layout is a date tree.
func previewKinds(t config.MediaType) []config.MediaType {
	if config.NormalizeType(t) == config.MediaTypeMixed {
		return []config.MediaType{config.MediaTypePhoto, config.MediaTypeVideo, config.MediaTypeAudio}
	}
	return config.KindsFor(t)
}

// handleStructurePreview (GET /api/structure/preview) shows where a
// structure template would place a few sample files: one fully tagged file
// per kind the library type holds, and one untagged file. It is what the
// library form shows under Structure, so a user sees the effect of a
// pattern instead of reading its grammar.
//
// The examples come from placeRel, the function uploads and Organize place
// real files with, so the preview cannot disagree with them about the
// template grammar or about when a file falls back to the inbox. Pure
// computation over made-up files: nothing from any library is read.
func (s *Server) handleStructurePreview(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	template := q.Get("template")
	kinds := previewKinds(config.MediaType(q.Get("type")))
	if len(kinds) == 0 {
		jsonError(w, http.StatusBadRequest, "type must be one of: video, photo, audio, mixed")
		return
	}
	inbox, err := config.CleanRelDir("inbox_path", q.Get("inbox_path"))
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if template != "" {
		if err := layout.Validate(template); err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	lib := config.Library{Structure: template, InboxPath: inbox}

	samples := make([]structureSample, 0, len(kinds)+1)
	if template != "" {
		for _, k := range kinds {
			samples = append(samples, structureSamples[k])
		}
	}
	first := structureSamples[kinds[0]].fields
	samples = append(samples, structureSample{"An untagged file", layout.Fields{
		Rating: -1, Base: first.Base, Ext: first.Ext,
	}})

	examples := make([]structureExample, 0, len(samples))
	for _, smp := range samples {
		rel, viaInbox, err := placeRel(lib, smp.fields, "", false)
		if err != nil {
			s.internalError(w, err)
			return
		}
		examples = append(examples, structureExample{Label: smp.label, Path: rel, ViaInbox: viaInbox})
	}
	writeJSON(w, map[string]any{"examples": examples})
}
