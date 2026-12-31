package db

// File is one media-file record. It is persisted as a single JSON
// document in the files.doc column; the indexed/filtered fields are
// exposed as generated columns over that JSON (see schema.go). Absent
// optional fields are omitted entirely (schemaless), so `--missing
// genre` maps to `genre IS NULL`. The per-type subdocument is populated
// only for the library's media type. These json tags define both the
// stored document and the API response shape.
type File struct {
	ID       string `json:"id,omitempty"`
	Library  string `json:"library"`
	Path     string `json:"path"` // relative to the library base
	Type     string `json:"type"`
	Size     int64  `json:"size"`
	Mtime    int64  `json:"mtime"`     // unix seconds
	LastSeen int64  `json:"last_seen"` // scan generation (unix nanos)
	// MetaMtime/MetaSize record the stat the metadata was extracted from,
	// so a later scan can tell whether the file has changed underneath the
	// index. See Store.PendingFiles.
	MetaMtime *int64 `json:"meta_mtime,omitempty"`
	MetaSize  *int64 `json:"meta_size,omitempty"`
	// Csig is the content signature: a hash over the file's size plus its
	// first and last 64 KiB (internal/scan/csig.go). It is what move
	// detection and dedupe compare, and it is a generated column, so it
	// must survive a round trip through this struct — PutFile marshals
	// the whole document, and a field missing here is a field erased on
	// write.
	Csig string `json:"csig,omitempty"`

	// Descriptive metadata (shared across types).
	Title         string `json:"title,omitempty"`
	Artist        string `json:"artist,omitempty"`
	Album         string `json:"album,omitempty"`
	AlbumArtist   string `json:"album_artist,omitempty"`
	Genre         string `json:"genre,omitempty"`
	Comment       string `json:"comment,omitempty"`
	Date          string `json:"date,omitempty"`
	CatalogNumber string `json:"catalog_number,omitempty"`
	Rating        *int   `json:"rating,omitempty"`
	Width         int    `json:"width,omitempty"`
	Height        int    `json:"height,omitempty"`

	// Keywords are user-defined tags, normalized (trimmed, lowercased,
	// deduped) by internal/keywords on write. Stored as a JSON array; the
	// derived file_keywords table indexes them for exact search and the
	// keywords_text generated column folds them into full-text search.
	Keywords []string `json:"keywords,omitempty"`

	// Capture location (shared across photo and video — both carry it).
	// GPS is the GeoJSON point; altitude/direction/accuracy are the rest
	// of the location block kept as flat siblings (not part of a GeoJSON
	// Point). See TC-0005.
	GPS       *GeoPoint `json:"gps,omitempty"`
	Altitude  *float64  `json:"altitude,omitempty"`  // meters; negative below sea level
	Direction *float64  `json:"direction,omitempty"` // compass heading the camera faced, degrees
	Accuracy  *float64  `json:"accuracy,omitempty"`  // horizontal positioning error, meters
	// Place is a resolved (reverse-geocoded) location, populated only when
	// the file already carries XMP/IPTC location tags — we never look it up.
	Place *Place `json:"place,omitempty"`

	// Type-specific technical metadata.
	Video *VideoMeta `json:"video,omitempty"`
	Photo *PhotoMeta `json:"photo,omitempty"`
	Audio *AudioMeta `json:"audio,omitempty"`

	// Loudness is an audio file's measured loudness, absent until the job
	// after a scan has measured it. It is beside Audio and not inside it
	// because every re-extract replaces that record whole, and a tag edit
	// must not cost a measurement that decodes the entire file. See
	// loudness.go.
	Loudness *Loudness `json:"loudness,omitempty"`
}

// VideoMeta is technical metadata for a video file.
type VideoMeta struct {
	Duration   float64         `json:"duration,omitempty"`
	VideoCodec string          `json:"video_codec,omitempty"`
	AudioCodec string          `json:"audio_codec,omitempty"`
	Bitrate    int64           `json:"bitrate,omitempty"`
	Chapters   []Chapter       `json:"chapters,omitempty"`
	Subtitles  []SubtitleTrack `json:"subtitles,omitempty"`
	// AudioTracks is every audio stream in file order, stored only when
	// there is more than one (AudioCodec is the first) — enough to name
	// each ("Audio 2: Apple spatial audio (APAC), 4 ch"), which is what the
	// encode plan tells a user before it drops one.
	AudioTracks []AudioTrack `json:"audio_tracks,omitempty"`
	// AudioCodecs is AudioTracks' codec-only predecessor, written for a
	// few hours on 2026-09-24; read only as a fallback for those rows,
	// never written. A re-extract replaces it.
	AudioCodecs []string `json:"audio_codecs,omitempty"`
	// CoverStream is the ffprobe stream index of an embedded cover-art
	// video stream (disposition.attached_pic), when the container has
	// one — a still image the camera/app/tagger embedded itself, as
	// opposed to the real video track. nil = no embedded cover.
	// internal/server/media.go prefers it over a time-based frame grab
	// when present and big enough for the requested thumbnail tier. See
	// mediainfo.Tech.CoverStreamIndex, has_cover (schema.go).
	CoverStream *int `json:"cover_stream,omitempty"`

	// Technical detail of the first real video stream, for display and for
	// explaining a playback failure (TC-0235): what ffprobe names, written
	// by the extractor, never searched or indexed. Each is absent (not
	// "unknown") when the file does not say, and absent on a record last
	// extracted before they existed; a re-extract (a rescan after the file
	// changes, or --refresh-all) fills them. Width and height are the
	// record's own top-level fields.
	Profile        string  `json:"profile,omitempty"`         // "Main", "High 10"
	Level          int     `json:"level,omitempty"`           // ffprobe's integer: 41 = H.264 4.1, 120 = HEVC 4.0
	PixFmt         string  `json:"pix_fmt,omitempty"`         // "yuv420p10le"
	BitDepth       int     `json:"bit_depth,omitempty"`       // derived from PixFmt
	FrameRate      float64 `json:"frame_rate,omitempty"`      // average, frames/second
	Rotation       int     `json:"rotation,omitempty"`        // clockwise degrees to turn the frame for display: 90, 180, 270
	ColorRange     string  `json:"color_range,omitempty"`     // "tv" / "pc"
	ColorSpace     string  `json:"color_space,omitempty"`     // "bt709", "bt2020nc"
	ColorTransfer  string  `json:"color_transfer,omitempty"`  // "smpte2084" (PQ), "arib-std-b67" (HLG)
	ColorPrimaries string  `json:"color_primaries,omitempty"` // "bt709", "bt2020"
}

// AudioTrack identifies one audio stream — the subset of
// mediainfo.Stream worth keeping in the index.
type AudioTrack struct {
	Codec    string `json:"codec,omitempty"`
	Tag      string `json:"tag,omitempty"` // container fourcc, e.g. "apac" when Codec is "none"
	Channels int    `json:"channels,omitempty"`
	Layout   string `json:"layout,omitempty"`
	Language string `json:"language,omitempty"`
	Title    string `json:"title,omitempty"`
}

// Chapter is one chapter mark on a media file: a start (and optional
// end) offset in seconds plus an optional title. Start has no omitempty
// so the first chapter's 0.0 offset is preserved.
type Chapter struct {
	Start float64 `json:"start"`
	End   float64 `json:"end,omitempty"`
	Title string  `json:"title,omitempty"`
}

// SubtitleTrack is one subtitle track on a video or audio file, as
// extracted from the container.
//
// Index is the track's position among the file's subtitle streams —
// 0-based, matching the ordinal ffmpeg's own "-map 0:s:N" selector
// expects — NOT ffprobe's own global stream index
// (mediainfo.SubtitleStream.Index), a different number on the same
// struct that is easy to reach for by mistake.
type SubtitleTrack struct {
	Index    int    `json:"index"`
	Language string `json:"language,omitempty"`
	// Ours reports whether this server wrote the track (its mov
	// handler_name equals subwrite.HandlerName). A track a user supplied
	// themselves is Ours == false and must never be presented as "the
	// transcript" or be a target subwrite would overwrite.
	Ours bool `json:"ours,omitempty"`
	// Codec is the ffprobe codec_name for this track ("mov_text",
	// "hdmv_pgs_subtitle", …). Empty for a track indexed before this field
	// existed — a plain rescan backfills it, nothing more is needed.
	Codec string `json:"codec,omitempty"`
	// Bitmap reports whether Codec is a picture-based subtitle format
	// (PGS, VobSub, DVB, XSub) that ffmpeg can only decode, never encode
	// to text — "-c:s webvtt" cannot convert a picture to text without
	// OCR. Computed once, at scan time, by
	// mediainfo.IsBitmapSubtitleCodec — the single classification this
	// server makes, so neither the write path nor the web client
	// re-derives the codec list. False for a text codec and, just as
	// importantly, false for a track with no Codec at all: an
	// already-indexed file must keep offering its CC button until it is
	// rescanned, not have it hidden because this field is simply absent.
	Bitmap bool `json:"bitmap,omitempty"`
}

// GeoPoint is a GeoJSON point [longitude, latitude].
type GeoPoint struct {
	Type        string    `json:"type"`
	Coordinates []float64 `json:"coordinates"` // [lon, lat]
}

// PhotoMeta is technical metadata for a photo. (Capture location lives
// on File, shared with video — see File.GPS.)
type PhotoMeta struct {
	Camera string `json:"camera,omitempty"`
}

// Place is a resolved location read from a file's XMP/IPTC location tags.
// All fields are optional — a file may carry only some. We never derive
// this from coordinates; it is preserved as-is when present.
type Place struct {
	City        string `json:"city,omitempty"`
	State       string `json:"state,omitempty"`
	Country     string `json:"country,omitempty"`
	CountryCode string `json:"country_code,omitempty"`
	Sublocation string `json:"sublocation,omitempty"`
}

// AudioMeta is technical metadata for an audio file.
type AudioMeta struct {
	Duration   float64 `json:"duration,omitempty"`
	AudioCodec string  `json:"audio_codec,omitempty"`
	Bitrate    int64   `json:"bitrate,omitempty"`
	SampleRate int     `json:"sample_rate,omitempty"`
	Channels   int     `json:"channels,omitempty"`
	Track      int     `json:"track,omitempty"`
	// Subtitles: .m4a/.m4b are MP4-family too, so an audio file can
	// legitimately carry a transcript track (subwrite.Supported covers
	// both) even though it has no video to display it over.
	Subtitles []SubtitleTrack `json:"subtitles,omitempty"`
	// HasCover reports whether the file carries embedded artwork. An
	// audio file's cover art is the only video-type stream ffprobe ever
	// reports for it (see mediainfo.Tech.CoverStreamIndex), so presence
	// alone is the whole signal — never true, never a real index to pick
	// between. Only ever set to true (never false) so its presence in the
	// stored doc is the check; see has_cover (schema.go).
	HasCover bool `json:"has_cover,omitempty"`
	// Catalog ids read from the file's own tags (TC-0228; tag names and
	// validity in internal/catalogid): the MusicBrainz release-group id
	// (a lowercase UUID) and the iTunes collection id (digits). Present
	// only when the file carries a valid one. Derived, like every field
	// here: a rescan rewrites the subdocument whole, so a removed tag
	// drops out. Not a generated column and not a search filter; they
	// show in the raw record (GET /api/files/{id}/raw) and exist so a
	// repeat artwork lookup can go by id.
	MusicBrainzReleaseGroupID string `json:"musicbrainz_releasegroup_id,omitempty"`
	ITunesCollectionID        string `json:"itunes_collection_id,omitempty"`
}

// Library is one per-library stats record (id is the library id).
type Library struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	FileCount int64  `json:"file_count"`
	TotalSize int64  `json:"total_size"`
	LastScan  *int64 `json:"last_scan,omitempty"`
	// Cached trash stats. TrashMeasured is when they were taken — reported so
	// a stale number is visibly stale rather than quietly wrong, which matters
	// for a library whose drive has been unplugged since the last scan.
	TrashBytes    int64 `json:"trash_bytes"`
	TrashFiles    int64 `json:"trash_files"`
	TrashMeasured int64 `json:"trash_measured,omitempty"`
	// Cached staging/temp stats, refreshed by temp_sweep. Same reasoning as
	// the trash fields above: neither .tc-staging nor a remux temp is
	// indexed, so size can only come from a walk.
	StagingBytes    int64 `json:"staging_bytes"`
	StagingFiles    int64 `json:"staging_files"`
	StagingMeasured int64 `json:"staging_measured,omitempty"`
	TempBytes       int64 `json:"temp_bytes"`
	TempFiles       int64 `json:"temp_files"`
	TempMeasured    int64 `json:"temp_measured,omitempty"`
}
