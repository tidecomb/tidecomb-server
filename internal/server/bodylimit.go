package server

import "net/http"

// defaultBodyLimit bounds every request body unless bodyLimits names the
// route. Every JSON request the API takes fits well inside it: id lists are
// 24-hex ids (about 38k per MiB), batch selections are filters capped at
// maxBatch, and a collection's full reorder at the import cap is ~540 KB.
const defaultBodyLimit = 1 << 20

// bodyLimits are the named exceptions to defaultBodyLimit, keyed by the
// registered route pattern. A negative limit means no cap.
var bodyLimits = map[string]int64{
	// A chunk is bounded only by the session's declared size (Content-Range
	// against upload_sessions.size), not by a fixed chunk length, and it is
	// streamed to disk rather than buffered, so a cap here protects nothing
	// and would break a client that sends larger chunks.
	"PATCH /api/uploads/{uid}": -1,
	// A whole export document; the handler applies the same 8 MiB itself.
	"POST /api/collections/import/match": 8 << 20,
	// A picture to embed as an audio file's artwork (TC-0187): one image, so
	// the handler's own cap (maxArtworkBytes) is the limit.
	"PUT /api/files/{id}/artwork": maxArtworkBytes,
}

// limitBodies bounds request bodies before any handler runs (TC-0182
// finding 3). Without it an unauthenticated POST /api/login could make the
// decoder buffer an arbitrarily large body before any credential check.
//
// A declared Content-Length over the limit is refused with 413 up front, so
// the handler (and, for login, the limiter and bcrypt) never runs. A chunked
// body has no declared length; MaxBytesReader stops it at the limit and the
// handler's own decode error answers, so memory stays bounded either way.
func limitBodies(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// mux.Handler only resolves the route; it does not serve r. The
		// same *Request is passed on (only its Body is swapped) because
		// metrics.Instrument reads the pattern back from it.
		_, pattern := mux.Handler(r)
		limit, ok := bodyLimits[pattern]
		if !ok {
			limit = defaultBodyLimit
		}
		if limit >= 0 && r.Body != nil && r.Body != http.NoBody {
			if r.ContentLength > limit {
				// The mux never dispatches this request, so set the
				// pattern it would have; metrics.Instrument reads it for
				// the route label.
				r.Pattern = pattern
				jsonError(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		mux.ServeHTTP(w, r)
	})
}
