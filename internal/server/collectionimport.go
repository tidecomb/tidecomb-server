// Importing a collection from a stage-4 export. Matching is the only new
// server verb this needs — creating the collection and populating it are
// the existing POST /collections and POST /collections/{id}/items, called
// by the client itself once a person has reviewed the match report. See
// TC-0063 for why no "commit" endpoint
// was built.
package server

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// importCandidate is one file the matcher considered for an ambiguous
// export item — enough for a human to tell them apart and pick one.
type importCandidate struct {
	FileID  string `json:"file_id"`
	Library string `json:"library"`
	Path    string `json:"path"`
}

// importMatch is one export item's matching result, at its position in
// the request's items array (so a client can zip the report back up
// against the export it already has, without re-sending titles just to
// have something to key on).
type importMatch struct {
	Index int `json:"index"`
	// Status is "matched", "ambiguous", or "missing" — the three buckets
	// the tracker item's own plan calls for.
	Status string `json:"status"`
	// Rung is which signal resolved a match (1-5), in the priority order
	// matchImportItem documents. 5 is explicitly the weakest — "worth
	// flagging in the report rather than accepting silently," per the
	// tracker item — so a client should visually distinguish a rung-5
	// match, not merge it silently in with the rest.
	Rung int `json:"rung,omitempty"`
	// FileID is set only when Status is "matched".
	FileID string `json:"file_id,omitempty"`
	// Candidates is set only when Status is "ambiguous" — every file the
	// rung that found more than one considered, so a person can pick.
	Candidates []importCandidate `json:"candidates,omitempty"`
}

// importMatchResp is the whole report: three counts for an at-a-glance
// summary, and every item's own result in export order.
type importMatchResp struct {
	Matched   int           `json:"matched"`
	Ambiguous int           `json:"ambiguous"`
	Missing   int           `json:"missing"`
	Items     []importMatch `json:"items"`
}

// maxImportItems bounds one match request. A collection is a curated set,
// not a whole library — this is generous for even a very large playlist
// while keeping one request's matching work bounded.
const maxImportItems = 20000

// handleCollectionImportMatch is the read-only half of importing a
// collection: given the `items` array from a stage-4 export (any
// server's — the header fields are decoded but unused, since portability
// is the whole point), it matches each item against the caller's own
// readable libraries and reports the result. It writes nothing — no
// collection, no membership — so a client can show the report and let a
// person resolve an ambiguous or missing item before anything is
// created.
//
// Gated on nothing collection-specific: this doesn't touch any
// collection yet, only searches libraries the caller can already read,
// same bar as /api/search.
func (s *Server) handleCollectionImportMatch(w http.ResponseWriter, r *http.Request) {
	var doc collectionExport
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&doc); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if len(doc.Items) == 0 {
		jsonError(w, http.StatusBadRequest, "no items to match")
		return
	}
	if len(doc.Items) > maxImportItems {
		jsonError(w, http.StatusBadRequest, "too many items in one import")
		return
	}
	id := caller(r)
	readable, err := s.readableLibraries(r.Context(), id)
	if err != nil {
		s.internalError(w, err)
		return
	}
	resp := importMatchResp{Items: make([]importMatch, len(doc.Items))}
	for i, it := range doc.Items {
		m, err := s.matchImportItem(r.Context(), id, readable, it)
		if err != nil {
			s.internalError(w, err)
			return
		}
		m.Index = i
		resp.Items[i] = m
		switch m.Status {
		case "matched":
			resp.Matched++
		case "ambiguous":
			resp.Ambiguous++
		default:
			resp.Missing++
		}
	}
	writeJSON(w, resp)
}

// matchImportItem runs one export item through the priority ladder the
// tracker item documents, most specific signal first:
//
//  1. csig + (library, path), both agreeing — the file is still exactly
//     where the export said, unchanged since.
//  2. csig alone, in a readable library — the file moved but the bytes
//     didn't; ambiguous if more than one file shares the signature (csig
//     is not unique — see POST /files/dedupe's own doc).
//  3. (library, path) exact, csig disagreeing or absent — the file is
//     still exactly where the export said, but something rewrote it
//     since (a rating/keyword edit or a convert — see stage 3, and the
//     csig-instability caveat on the export format itself).
//  4. path alone, in any readable library — the library was renamed or
//     re-created; ambiguous if the same relative path exists in more
//     than one readable library.
//  5. size plus at least one of title/artist/album, case-insensitive —
//     the layout changed too. The weakest signal: even a single hit
//     here is reported (Rung: 5) rather than silently trusted the way
//     rungs 1-4 are.
//
// An ambiguous rung stops here and reports its candidates; it does not
// fall through to a weaker rung to try to break the tie, since guessing
// among several real files on a weaker signal is exactly the silent-
// wrong-match the ladder exists to avoid — a person resolves that from
// the report, not this function. A rung that finds *nothing* does fall
// through, which is the documented reason rungs 3-5 exist at all: csig
// goes cold (absent a match, not ambiguous) under exactly the edits
// stage 3 makes routine, and the lower rungs are how those files are
// still found.
func (s *Server) matchImportItem(ctx context.Context, id identity, readable []string, it collectionExportItem) (importMatch, error) {
	// Rungs 1 and 3 share one lookup: (library, path) is the table's own
	// natural key, so a hit is unambiguous by construction. Csig decides
	// which of the two rungs it is.
	if it.Library != "" && it.Path != "" && id.canRead(it.Library) {
		f, ok, err := s.store.FileByLibraryPath(ctx, it.Library, it.Path)
		if err != nil {
			return importMatch{}, err
		}
		if ok {
			rung := 3
			if it.Csig != "" && it.Csig == f.Csig {
				rung = 1
			}
			return importMatch{Status: "matched", Rung: rung, FileID: f.ID}, nil
		}
	}

	// Rung 2: csig alone, wherever the caller can read.
	if it.Csig != "" {
		files, err := s.store.FilesByCsig(ctx, it.Csig, readable)
		if err != nil {
			return importMatch{}, err
		}
		switch len(files) {
		case 0:
			// Cold, not ambiguous — fall through to path/archive matching.
		case 1:
			return importMatch{Status: "matched", Rung: 2, FileID: files[0].ID}, nil
		default:
			return importMatch{Status: "ambiguous", Candidates: candidatesFrom(files)}, nil
		}
	}

	// Rung 4: path alone, in any readable library.
	if it.Path != "" {
		files, err := s.store.FilesByPath(ctx, it.Path, readable)
		if err != nil {
			return importMatch{}, err
		}
		switch len(files) {
		case 0:
			// Falls through to rung 5.
		case 1:
			return importMatch{Status: "matched", Rung: 4, FileID: files[0].ID}, nil
		default:
			return importMatch{Status: "ambiguous", Candidates: candidatesFrom(files)}, nil
		}
	}

	// Rung 5: size plus an archive field — the weakest signal, still
	// surfaced as "matched" (with Rung: 5) rather than a fourth bucket,
	// since a client already has everything it needs to flag it from
	// Rung alone.
	if it.Size > 0 {
		files, err := s.store.FilesBySizeAndArchive(ctx, it.Size, it.Title, it.Artist, it.Album, readable)
		if err != nil {
			return importMatch{}, err
		}
		switch len(files) {
		case 1:
			return importMatch{Status: "matched", Rung: 5, FileID: files[0].ID}, nil
		case 0:
			// Falls through to "missing" below.
		default:
			return importMatch{Status: "ambiguous", Candidates: candidatesFrom(files)}, nil
		}
	}

	// Rung 6: recorded, never silently dropped — the caller's Missing
	// count is exactly this.
	return importMatch{Status: "missing"}, nil
}

func candidatesFrom(files []db.File) []importCandidate {
	out := make([]importCandidate, len(files))
	for i, f := range files {
		out[i] = importCandidate{FileID: f.ID, Library: f.Library, Path: f.Path}
	}
	return out
}
