package dateset

import (
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/photowrite"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/tagwriter"
)

// Layout is the string form a mtime-derived date is written as: a
// human-readable local timestamp, the same shape the photo extractor
// normalizes to and one exiftool/kid3 both round-trip. Storing raw epoch
// was rejected: the descriptive date is a display field that date-tree
// organizing parses for {year}/{month}, and exiftool cannot write an epoch
// (or even a bare year) into EXIF.
const Layout = "2006-01-02 15:04:05"

// FromMtime formats a file's mtime (Unix seconds, local) the way a date tag
// derived from it is written and compared.
func FromMtime(mtime int64) string {
	return time.Unix(mtime, 0).Format(Layout)
}

// ShouldBackfill decides whether a file of the given kind should get a
// mtime-derived date tag, given its library's override (config.Library's
// BackfillDate: "", "always" or "never") and the global
// backfill_date_from_mtime setting.
//
// An explicit library override applies regardless of kind. Left at ""
// ("use the global default"), an audio-kind file stays off regardless of
// the global setting — this deliberately does NOT follow
// config.KindsFor(lib.Type): a mixed library can hold audio files
// alongside photos/video, and gating by the library's Type rather than
// each file's own kind would leave those unprotected, which is exactly
// the case this exists to cover. An audio file's date tag is
// conventionally year-only; a specific mtime-derived date is more likely
// wrong than useful for an old recording, and it's better to leave it
// unset for now — pending something that can actually look the date up,
// the way Plex/Jellyfin do — than to guess. Everything else follows the
// global setting.
func ShouldBackfill(kind config.MediaType, libOverride string, globalOn bool) bool {
	switch libOverride {
	case config.BackfillDateAlways:
		return true
	case config.BackfillDateNever:
		return false
	default: // "" = use the global default
		if kind == config.MediaTypeAudio {
			return false
		}
		return globalOn
	}
}

// Apply writes next as abs's date tag, using the writer for kind. Route is
// always "" for a photo (exiftool has no in-place/copy distinction to
// report); a caller instrumenting tagwrite.Route-based metrics can wrap
// this call unconditionally, since a route-based metric is a no-op on an
// empty route.
func Apply(kind config.MediaType, abs, next string, protect tagwrite.Protection) (tagwrite.Route, error) {
	if kind == config.MediaTypePhoto {
		return "", photowrite.Write(abs, photowrite.Fields{Date: &next})
	}
	return tagwriter.WriteNormalizing(abs, tagwrite.Fields{Date: &next}, protect)
}
