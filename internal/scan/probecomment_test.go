package scan

import (
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
)

func TestFillTagsFromProbeLanguageComment(t *testing.T) {
	for _, key := range []string{"comment", "comment-eng", "comment-xxx"} {
		var tags mp4tags.Tags
		fillTagsFromProbe(&tags, &mediainfo.Tech{Tags: map[string]string{key: "note"}})
		if tags.Comment != "note" {
			t.Errorf("%s: comment = %q", key, tags.Comment)
		}
	}
}
