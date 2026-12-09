package artlookup

import (
	"errors"
	"fmt"
	"net"
	"time"
)

// serverRetries are the waits before asking again after a 500, 502 or 504: a
// catalog's passing fault, not a rate limit (503 is, see backoffs), so the
// waits are short and a run goes on when they are used up.
var serverRetries = []time.Duration{2 * time.Second, 5 * time.Second}

// StatusError is a catalog answering with an unexpected HTTP status.
type StatusError struct {
	Host string
	Code int
}

func (e *StatusError) Error() string { return fmt.Sprintf("%s answered %d", e.Host, e.Code) }

// describe says in a user's words what went wrong asking source. The error
// itself, with hosts and URLs, is for the log (Result.Detail).
func describe(source string, err error) string {
	name := "iTunes"
	if source == SourceMusicBrainz {
		name = "MusicBrainz"
	}
	var status *StatusError
	var network net.Error
	switch {
	case errors.As(err, &status) && status.Code >= 500:
		return fmt.Sprintf("%s had a temporary problem (error %d)", name, status.Code)
	case errors.As(err, &status):
		return fmt.Sprintf("%s turned the request down (error %d)", name, status.Code)
	case errors.As(err, &network):
		return name + " could not be reached"
	}
	return name + " could not answer"
}

// failed records one source's failure on a result.
func (r *Result) failed(source string, err error) {
	r.Errors = append(r.Errors, describe(source, err))
	r.Detail = append(r.Detail, source+": "+err.Error())
}
