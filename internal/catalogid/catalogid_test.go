package catalogid

import "testing"

const uuid = "0f3c9a1e-1b2c-4d5e-8f90-123456789abc"

func TestFrame(t *testing.T) {
	for _, tc := range []struct {
		path, field, want string
	}{
		{"a.mp3", FieldMusicBrainzReleaseGroup, "MusicBrainz Release Group Id"},
		{"a.M4A", FieldMusicBrainzReleaseGroup, "MusicBrainz Release Group Id"},
		{"a.m4b", FieldMusicBrainzReleaseGroup, "MusicBrainz Release Group Id"},
		{"a.flac", FieldMusicBrainzReleaseGroup, "MUSICBRAINZ_RELEASEGROUPID"},
		{"a.mp3", FieldITunesCollection, "TIDECOMB_ITUNES_COLLECTION_ID"},
		{"a.flac", FieldITunesCollection, "TIDECOMB_ITUNES_COLLECTION_ID"},
		{"a.ogg", FieldMusicBrainzReleaseGroup, ""},
		{"a.mp4", FieldITunesCollection, ""},
		{"a.mp3", "comment", ""},
	} {
		if got := Frame(FormatOf(tc.path), tc.field); got != tc.want {
			t.Errorf("Frame(%s, %s) = %q, want %q", tc.path, tc.field, got, tc.want)
		}
	}
}

func TestValid(t *testing.T) {
	for _, tc := range []struct {
		field, v string
		ok       bool
	}{
		{FieldMusicBrainzReleaseGroup, uuid, true},
		{FieldMusicBrainzReleaseGroup, "0F3C9A1E-1B2C-4D5E-8F90-123456789ABC", false}, // writes take lowercase only
		{FieldMusicBrainzReleaseGroup, uuid + "\n", false},
		{FieldMusicBrainzReleaseGroup, "", false},
		{FieldMusicBrainzReleaseGroup, "../release/" + uuid, false},
		{FieldITunesCollection, "1440650428", true},
		{FieldITunesCollection, "1", true},
		{FieldITunesCollection, "1234567890123456", false},
		{FieldITunesCollection, "-1", false},
		{FieldITunesCollection, "12 34", false},
		{FieldITunesCollection, "١٢٣", false}, // non-ASCII digits
		{"title", "x", false},
	} {
		if got := Valid(tc.field, tc.v); got != tc.ok {
			t.Errorf("Valid(%s, %q) = %v, want %v", tc.field, tc.v, got, tc.ok)
		}
	}
}

func TestFromProbe(t *testing.T) {
	for _, tc := range []struct {
		name string
		tags map[string]string
		want IDs
	}{
		{"id3/mp4 key", map[string]string{"musicbrainz release group id": uuid, "tidecomb_itunes_collection_id": "42"},
			IDs{uuid, "42"}},
		{"vorbis key", map[string]string{"musicbrainz_releasegroupid": uuid}, IDs{MusicBrainzReleaseGroup: uuid}},
		{"upper-case uuid, padded", map[string]string{"musicbrainz_releasegroupid": " 0F3C9A1E-1B2C-4D5E-8F90-123456789ABC "},
			IDs{MusicBrainzReleaseGroup: uuid}},
		{"invalid values dropped", map[string]string{"musicbrainz_releasegroupid": "not-an-id", "tidecomb_itunes_collection_id": "abc"},
			IDs{}},
		{"invalid first key falls through", map[string]string{"musicbrainz release group id": "x", "musicbrainz_releasegroupid": uuid},
			IDs{MusicBrainzReleaseGroup: uuid}},
		{"none", nil, IDs{}},
	} {
		if got := FromProbe(tc.tags); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestFromFreeformAndOr(t *testing.T) {
	got := FromFreeform(map[string]string{"MUSICBRAINZ RELEASE GROUP ID": uuid})
	if got != (IDs{MusicBrainzReleaseGroup: uuid}) {
		t.Fatalf("FromFreeform = %+v", got)
	}
	got = got.Or(IDs{MusicBrainzReleaseGroup: "other", ITunesCollection: "7"})
	if got != (IDs{uuid, "7"}) {
		t.Fatalf("Or = %+v", got)
	}
}
