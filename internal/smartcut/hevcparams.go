package smartcut

import (
	"context"
	"fmt"
	"regexp"
	"strconv"

	"github.com/tidecomb/tidecomb-server/internal/nice"
	"github.com/tidecomb/tidecomb-server/internal/x265"
)

// ⚠️ The re-encoded head and tail must be coded with the source's HEVC tools.
//
// The joined track holds one set of HEVC parameter sets (the first segment's),
// and the copied middle's slices are decoded with them, so an edge coded with
// another setting does not decode ("Could not find ref with POC", "Skipping
// invalid undecodable NALU") or, worse, decodes to the wrong picture (a
// different chroma QP offset or constrained intra prediction does). x265's own
// defaults cannot be relied on to agree: WPP is on by default and off when x265
// has no thread pool (internal/x265), and encoders differ in all the rest.
//
// Each row of hevcTools is a setting that was found, by a synthetic source that
// did not cut or cut wrongly (internal/ffmpegcompat), to need matching. A new
// row needs a source in that suite first. Settings not listed are x265's
// default, and the decode check stands behind them for the ones that fail loud.

// hevcTool maps one trace_headers field to the x265 option that sets it.
type hevcTool struct {
	field string
	// opt returns the "-x265-params" entry for the source's value v. The map
	// holds every field read, for a setting that depends on another.
	opt func(v int, all map[string]int) string
}

func flag(name string) func(int, map[string]int) string {
	return func(v int, _ map[string]int) string { return fmt.Sprintf("%s=%d", name, v) }
}

var hevcTools = []hevcTool{
	{"entropy_coding_sync_enabled_flag", flag("wpp")},
	{"sample_adaptive_offset_enabled_flag", flag("sao")},
	{"sign_data_hiding_enabled_flag", flag("signhide")},
	{"weighted_pred_flag", flag("weightp")},
	{"weighted_bipred_flag", flag("weightb")},
	{"transform_skip_enabled_flag", flag("tskip")},
	{"strong_intra_smoothing_enabled_flag", flag("strong-intra-smoothing")},
	{"constrained_intra_pred_flag", flag("constrained-intra")},
	{"amp_enabled_flag", flag("amp")},
	{"sps_temporal_mvp_enabled_flag", flag("temporal-mvp")},
	{"pps_cb_qp_offset", flag("cbqpoffs")},
	{"pps_cr_qp_offset", flag("crqpoffs")},
	// x265 derives the transform hierarchy depth as its option minus one.
	{"max_transform_hierarchy_depth_intra", func(v int, _ map[string]int) string { return fmt.Sprintf("tu-intra-depth=%d", v+1) }},
	{"max_transform_hierarchy_depth_inter", func(v int, _ map[string]int) string { return fmt.Sprintf("tu-inter-depth=%d", v+1) }},
	// Sizes are coded as logarithms; the CTU and transform sizes need both fields.
	{"log2_diff_max_min_luma_coding_block_size", func(v int, a map[string]int) string {
		if m, ok := a["log2_min_luma_coding_block_size_minus3"]; ok {
			return fmt.Sprintf("ctu=%d:min-cu-size=%d", 1<<(m+3+v), 1<<(m+3))
		}
		return ""
	}},
	{"log2_diff_max_min_luma_transform_block_size", func(v int, a map[string]int) string {
		if m, ok := a["log2_min_luma_transform_block_size_minus2"]; ok {
			return fmt.Sprintf("max-tu-size=%d", 1<<(m+2+v))
		}
		return ""
	}},
	// The reference picture buffer's size. x265's default (three references plus
	// the pyramid's) gives 4; a source asking for more writes dts that run
	// ahead of the edges' at a seam. Only a larger buffer needs naming.
	{"sps_max_dec_pic_buffering_minus1[0]", func(v int, _ map[string]int) string {
		if v > 4 {
			return fmt.Sprintf("ref=%d", v)
		}
		return ""
	}},
	// B-frame reordering sets how far a frame's dts trails its pts. An edge with
	// a deeper reorder than the copied middle, or the reverse, writes timestamps
	// that go backwards at the seam. x265's default is two (a B-pyramid).
	{"sps_max_num_reorder_pics[0]", func(v int, _ map[string]int) string {
		switch v {
		case 0:
			return "bframes=0"
		case 1:
			return "no-b-pyramid=1"
		}
		return ""
	}},
}

// readOnly are fields that are read only to be combined by another row.
var readOnly = []string{"log2_min_luma_coding_block_size_minus3", "log2_min_luma_transform_block_size_minus2"}

var fieldRE = map[string]*regexp.Regexp{}

func fieldPattern(name string) *regexp.Regexp {
	re, ok := fieldRE[name]
	if !ok {
		// trace_headers prints: bit offset, name, bits, "= value".
		re = regexp.MustCompile(`(?m)\b` + regexp.QuoteMeta(name) + `\s+[01]*\s+=\s+(-?\d+)\b`)
		fieldRE[name] = re
	}
	return re
}

func init() { // compile once, before any goroutine reads the map
	for _, t := range hevcTools {
		fieldPattern(t.field)
	}
	for _, n := range readOnly {
		fieldPattern(n)
	}
}

// hevcParams are the values read from a source, by trace_headers field name.
type hevcParams map[string]int

// sourceHEVC reads src's HEVC settings from its first parameter sets. ok is
// false when none could be read.
func sourceHEVC(ctx context.Context, src string) (hevcParams, bool) {
	out, err := nice.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-i", src,
		"-map", "0:v:0", "-c:v", "copy", "-bsf:v", "trace_headers", "-frames:v", "1", "-f", "null", "-").CombinedOutput()
	if err != nil {
		return nil, false
	}
	p := parseHEVC(out)
	return p, len(p) > 0
}

func parseHEVC(log []byte) hevcParams {
	p := hevcParams{}
	read := func(name string) {
		if m := fieldPattern(name).FindSubmatch(log); m != nil {
			if n, err := strconv.Atoi(string(m[1])); err == nil {
				p[name] = n
			}
		}
	}
	for _, t := range hevcTools {
		read(t.field)
	}
	for _, n := range readOnly {
		read(n)
	}
	return p
}

// edgeX265Args is the "-x265-params" for the re-encoded head and tail: pool is
// x265.PoolParam's answer, p the source's settings (nil when unread).
func edgeX265Args(pool string, p hevcParams) []string {
	settings := []string{pool}
	for _, t := range hevcTools {
		if v, ok := p[t.field]; ok {
			settings = append(settings, t.opt(v, p))
		}
	}
	return x265.Args(settings...)
}
