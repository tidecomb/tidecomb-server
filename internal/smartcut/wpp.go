package smartcut

import (
	"context"
	"regexp"

	"github.com/tidecomb/tidecomb-server/internal/nice"
	"github.com/tidecomb/tidecomb-server/internal/x265"
)

// wppFlag matches the PPS field in trace_headers' log: bit offset, name, bits,
// value.
var wppFlag = regexp.MustCompile(`\bentropy_coding_sync_enabled_flag\s+[01]\s+=\s+([01])\b`)

// sourceWPP reports whether src's HEVC video uses WPP, read from the first
// picture parameter set. ok is false when it could not be read.
func sourceWPP(ctx context.Context, src string) (wpp, ok bool) {
	out, err := nice.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-i", src,
		"-map", "0:v:0", "-c:v", "copy", "-bsf:v", "trace_headers", "-frames:v", "1", "-f", "null", "-").CombinedOutput()
	if err != nil {
		return false, false
	}
	return parseWPP(out)
}

func parseWPP(log []byte) (wpp, ok bool) {
	m := wppFlag.FindSubmatch(log)
	if m == nil {
		return false, false
	}
	return string(m[1]) == "1", true
}

// edgeX265Args is the "-x265-params" for the re-encoded head and tail.
//
// ⚠️ Their WPP setting must be the source's. The joined track holds one set
// of HEVC parameter sets (the first segment's), so slices coded the other way
// do not decode: "Could not find ref with POC" or "Skipping invalid
// undecodable NALU", in both directions. x265 turns WPP on by default, and
// off when it has no thread pool (internal/x265), so neither default can be
// relied on. pool is x265.PoolParam's answer; an unread source flag leaves
// x265's own default, and the decode check still stands behind it.
func edgeX265Args(pool string, wpp, ok bool) []string {
	setting := ""
	switch {
	case ok && wpp:
		setting = "wpp=1"
	case ok:
		setting = "wpp=0"
	}
	return x265.Args(pool, setting)
}
