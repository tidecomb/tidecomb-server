package cli

import (
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// TestSourceExtsFor covers which legacy formats each library type offers to
// convert. The gate is the library's kinds, not its type directly, so a
// mixed library gets both lists and a photo library is skipped entirely.
func TestSourceExtsFor(t *testing.T) {
	cases := []struct {
		typ            config.MediaType
		wantVideoExts  bool
		wantAudioExts  bool
		wantNothingFor bool
	}{
		{typ: config.MediaTypeVideo, wantVideoExts: true},
		{typ: config.MediaTypeAudio, wantAudioExts: true},
		{typ: config.MediaTypeMixed, wantVideoExts: true, wantAudioExts: true},
		{typ: config.MediaTypePhoto, wantNothingFor: true},
	}
	for _, c := range cases {
		t.Run(string(c.typ), func(t *testing.T) {
			got := sourceExtsFor(c.typ)
			if c.wantNothingFor {
				if len(got) != 0 {
					t.Fatalf("photo libraries have nothing to convert, got %v", got)
				}
				return
			}
			if has := contains(got, ".avi"); has != c.wantVideoExts {
				t.Errorf(".avi present = %v, want %v (%v)", has, c.wantVideoExts, got)
			}
			if has := contains(got, ".wav"); has != c.wantAudioExts {
				t.Errorf(".wav present = %v, want %v (%v)", has, c.wantAudioExts, got)
			}
		})
	}
}

// TestSourceExtsAreIndexed guards against offering to convert a format the
// scanner does not index: the conversion reindexes the file in place by id,
// which only means anything if the source had a record to begin with.
func TestSourceExtsAreIndexed(t *testing.T) {
	for _, ext := range sourceExtsFor(config.MediaTypeMixed) {
		kind, ok := scan.KindForExt("x" + ext)
		if !ok {
			t.Errorf("%s is offered for conversion but is not an indexed extension", ext)
			continue
		}
		// And the kind must match the list it came from, since that is what
		// picks the destination container.
		wantAudio := contains(convertAudioExts, ext)
		if isAudio := kind == config.MediaTypeAudio; isAudio != wantAudio {
			t.Errorf("%s indexes as %s, which does not match the list it is in", ext, kind)
		}
	}
}

// TestSourceExtsExcludeSupportedFormats pins the judgement call: a format is
// not offered for conversion merely because it is old. These all carry
// ratings and tags natively, so rewriting them would be churn.
func TestSourceExtsExcludeSupportedFormats(t *testing.T) {
	all := sourceExtsFor(config.MediaTypeMixed)
	for _, ext := range []string{".mkv", ".mov", ".mp4", ".m4a", ".mp3", ".flac", ".ogg", ".opus"} {
		if contains(all, ext) {
			t.Errorf("%s carries its own metadata and must not be offered for conversion", ext)
		}
	}
	// Nor may a target container be its own source, which would convert a
	// file onto itself forever.
	for _, ext := range all {
		if ext == ".mp4" || ext == ".m4a" {
			t.Errorf("%s is a conversion target and cannot also be a source", ext)
		}
	}
}

// TestConvertLongMentionsTheLossyCase makes sure the one destructive part of
// this command stays documented where the user actually reads it. Converting
// audio re-encodes, and the help is what says so before --apply is typed.
func TestConvertLongMentionsTheLossyCase(t *testing.T) {
	long := convertCmd.Long
	for _, want := range []string{"re-encode", ".m4a", "--quality"} {
		if !strings.Contains(long, want) {
			t.Errorf("convert help should mention %q", want)
		}
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
