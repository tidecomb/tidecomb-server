package metrics

import (
	"io"
	"net/http"
	"time"
)

// timeNow and timeSince are indirected so tests can measure without sleeping.
var (
	timeNow   = time.Now
	timeSince = func(t time.Time) float64 { return time.Since(t).Seconds() }
)

// recorder wraps a ResponseWriter to capture the status code.
//
// The interesting part is what it forwards. A ResponseWriter wrapper silently
// removes any optional interface the original implemented, and two of them
// matter here:
//
//   - io.ReaderFrom — http.ServeContent, which serves every byte of media this
//     product streams, takes that fast path to hand the file to the kernel.
//     Dropping it turns every video stream into a userspace copy loop, and
//     nothing about it fails: it just gets slower and hotter, which is the
//     worst way for an observability change to be wrong.
//   - http.Flusher — without it a streaming response buffers.
//
// This is why the wrapper is deliberately thin and lives beside the metrics
// rather than being a generic middleware helper: it exists to be audited.
type recorder struct {
	http.ResponseWriter
	status  int
	written bool
}

func newRecorder(w http.ResponseWriter) *recorder {
	return &recorder{ResponseWriter: w, status: http.StatusOK}
}

func (r *recorder) WriteHeader(code int) {
	if !r.written {
		r.status = code
		r.written = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	r.written = true // an implicit 200
	return r.ResponseWriter.Write(b)
}

// ReadFrom keeps the sendfile path available to http.ServeContent.
func (r *recorder) ReadFrom(src io.Reader) (int64, error) {
	r.written = true
	if rf, ok := r.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	return io.Copy(r.ResponseWriter, src)
}

// Flush forwards to the underlying writer when it can flush.
func (r *recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the original writer, which is the
// modern way for a handler to ask for deadlines or flushing through a wrapper.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
