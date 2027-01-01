// Collections API: user-owned groups of media files (audio playlists,
// photo albums, video groupings, camera rolls). A collection is owned by its
// creator and shared with other users at a per-user role (admin/viewer),
// mirroring the per-library role model. Membership is by file id and spans
// libraries; a collection's type names the kinds it accepts (config.KindsFor),
// so a "mixed" collection holds stills and clips together while a single-kind
// one admits only its own. Handlers are wired in New under auth (per-user
// authorization is enforced per handler, not by adminOnly).
package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/synccap"
)

// A caller's effective role on a collection. "owner" is also granted to a
// global admin (admin override). Ranked so a handler can require a minimum.
const (
	collRoleNone   = ""
	collRoleViewer = "viewer"
	collRoleAdmin  = "admin"
	collRoleOwner  = "owner"
)

func collRoleRank(role string) int {
	switch role {
	case collRoleOwner:
		return 3
	case collRoleAdmin:
		return 2
	case collRoleViewer:
		return 1
	default:
		return 0
	}
}

// collectionInfo is a collection with the caller's view of it (effective
// role, ownership) and resolvable-member counts for sync planning.
type collectionInfo struct {
	ID          string `json:"id"`
	OwnerID     string `json:"owner_id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Membership  string `json:"membership"` // "static" | "dynamic"
	Query       string `json:"query"`      // saved search JSON; "" for static
	Ordered     bool   `json:"ordered"`
	Description string `json:"description"`
	// SyncMaxBitrate caps the audio bitrate a device sync downsizes this
	// collection's files to ("96k"|"128k"|"160k"|"192k"), or "" for no cap.
	// Meaningful only when Type is "audio" or "mixed" — see syncMaxBitrate.
	SyncMaxBitrate string `json:"sync_max_bitrate"`
	// SyncTranscodeVideo controls whether a device sync converts a file its
	// platform cannot decode ("transcode", the default meant by ""), leaves
	// it off the device instead ("skip"), or downloads it unplayable as
	// today ("original"). Meaningful only when Type is "video" or "mixed" —
	// see syncTranscodeVideo. The per-file decision (which files qualify)
	// is the requesting client's, not this setting's.
	SyncTranscodeVideo string `json:"sync_transcode_video"`
	// DefaultView is the layout the dashboard opens this collection in
	// ("list"|"table"|"grid"), or "" to fall back to the type default —
	// mirroring a library's DefaultView. See defaultView.
	DefaultView string `json:"default_view"`
	// Columns is the ordered list-view column selection, or nil/empty to
	// fall back to the per-type default — mirroring a library's Columns
	// exactly, down to the validator (see columns).
	Columns []string `json:"columns"`
	// VolumeLeveling is whether a client raises this collection's quiet songs
	// as it plays them (TC-0266). On unless turned off for an audio
	// collection; always false for any other type. It stays a boolean and is
	// always sent: installed apps cannot read a collection without it.
	VolumeLeveling bool `json:"volume_leveling"`
	// VolumeLevelingLevel is how far: "off"|"normal"|"stronger". "off" exactly
	// when VolumeLeveling is false.
	VolumeLevelingLevel string `json:"volume_leveling_level"`

	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
	ItemCount int    `json:"item_count"`
	TotalSize int64  `json:"total_size"`
	IsOwner   bool   `json:"is_owner"`
	Role      string `json:"role"` // caller's effective role: owner|admin|viewer
	// Kinds breaks ItemCount down by the members' own media kind (video/photo/
	// audio), for the management page's kind-breakdown column. Present only
	// when asked for (collInfo's withKinds) — like TotalSize, it costs an
	// extra query per collection, which the sidebar's plain list should
	// never pay for rendering every visible collection at once.
	Kinds map[string]int64 `json:"kinds,omitempty"`
}

// collectionShare is one sharing grant in the API.
type collectionShare struct {
	UserID   string `json:"user_id"`
	Username string `json:"username"`
	Role     string `json:"role"`
}

// collectionRole computes a caller's effective role on a collection: owner
// if they created it (or are a global admin), otherwise their grant role,
// otherwise none.
func (s *Server) collectionRole(ctx context.Context, id identity, c *db.Collection) (string, error) {
	if id.userID != "" && id.userID == c.OwnerID {
		return collRoleOwner, nil
	}
	if id.admin {
		return collRoleOwner, nil // global admin acts as owner
	}
	if id.userID == "" {
		return collRoleNone, nil
	}
	role, ok, err := s.store.GetGrant(ctx, c.ID, id.userID)
	if err != nil {
		return "", err
	}
	if !ok {
		return collRoleNone, nil
	}
	return role, nil
}

// collectionWithRole loads the {id} collection and enforces the minimum
// role. A collection the caller has no access to is reported as not found
// (no existence leak); present-but-insufficient is forbidden. On any error
// it writes the response and returns nil.
func (s *Server) collectionWithRole(w http.ResponseWriter, r *http.Request, minRank int) (*db.Collection, string) {
	c, err := s.store.GetCollection(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			jsonError(w, http.StatusNotFound, "collection not found")
			return nil, ""
		}
		s.internalError(w, err)
		return nil, ""
	}
	role, err := s.collectionRole(r.Context(), caller(r), c)
	if err != nil {
		s.internalError(w, err)
		return nil, ""
	}
	if collRoleRank(role) == 0 {
		jsonError(w, http.StatusNotFound, "collection not found")
		return nil, ""
	}
	if collRoleRank(role) < minRank {
		jsonError(w, http.StatusForbidden, "insufficient access to this collection")
		return nil, ""
	}
	return c, role
}

// collInfo builds the API view of a collection, counting resolvable
// members. For a dynamic collection that count is the saved search's
// current result count, so it changes as the metadata does — which is the
// feature, but also means it is a query rather than a lookup.
//
// withSize asks for total_size as well, and withKinds for the per-kind
// breakdown. Both are off on the plain list path and on after a write,
// because each costs an extra query per collection — counting is
// index-friendly, summing or grouping extracts from every matching row —
// and the sidebar renders every visible collection at once. Only the
// management page's list (GET /api/collections?with_size=1&with_kinds=1)
// and a single collection's own GET pay for either.
//
// Both branches resolve through the same trio (search.BuildWhere, then
// CountFiles/SumFilesSize/CountFilesByKind) restricted to the caller's
// readable libraries — for the dynamic branch because dynamicQuery already
// folds access control into the query it builds, for the static branch
// because a shared collection can span libraries the viewer cannot read
// and its stats must agree with what GET .../items actually shows them,
// not with what collection_items merely contains.
func (s *Server) collInfo(ctx context.Context, id identity, c *db.Collection, role, callerUserID string, withSize, withKinds bool) (collectionInfo, error) {
	var count, size int64
	var kinds map[string]int64
	if c.IsDynamic() {
		q, err := s.dynamicQuery(ctx, id, c)
		if err != nil {
			// A stored query that no longer parses must not take the
			// whole list down with it. Report it as empty; opening the
			// collection surfaces the real error.
			count, size = 0, 0
		} else if q == nil {
			count, size = 0, 0
		} else {
			where, args, err := search.BuildWhere(*q)
			if err != nil {
				return collectionInfo{}, err
			}
			if withSize {
				count, size, err = s.store.SumFilesSize(ctx, where, args)
			} else {
				count, err = s.store.CountFiles(ctx, where, args)
			}
			if err != nil {
				return collectionInfo{}, err
			}
			if withKinds {
				if kinds, _, err = s.store.CountFilesByKind(ctx, where, args); err != nil {
					return collectionInfo{}, err
				}
			}
		}
	} else {
		items, err := s.store.ListCollectionItems(ctx, c.ID)
		if err != nil {
			return collectionInfo{}, err
		}
		readable, err := s.readableLibraries(ctx, id)
		if err != nil {
			return collectionInfo{}, err
		}
		// Mirrors dynamicQuery's own guard: an empty Scope means
		// "unrestricted" to search.BuildWhere (nil is how an admin's own
		// no-restriction is spelled), so a non-admin who can read nothing
		// is short-circuited here rather than handed an empty Scope that
		// would silently count every member regardless of readability.
		if len(items) > 0 && (id.admin || len(readable) > 0) {
			ids := make([]string, len(items))
			for i, it := range items {
				ids[i] = it.FileID
			}
			where, args, err := search.BuildWhere(search.Query{IDs: ids, Scope: readable})
			if err != nil {
				return collectionInfo{}, err
			}
			if withSize {
				count, size, err = s.store.SumFilesSize(ctx, where, args)
			} else {
				count, err = s.store.CountFiles(ctx, where, args)
			}
			if err != nil {
				return collectionInfo{}, err
			}
			if withKinds {
				if kinds, _, err = s.store.CountFilesByKind(ctx, where, args); err != nil {
					return collectionInfo{}, err
				}
			}
		}
	}
	return collectionInfo{
		ID: c.ID, OwnerID: c.OwnerID, Name: c.Name, Type: c.Type,
		Membership: c.Membership, Query: c.Query,
		Ordered: c.Ordered, Description: c.Description,
		SyncMaxBitrate:      c.SyncMaxBitrate,
		SyncTranscodeVideo:  c.SyncTranscodeVideo,
		DefaultView:         c.DefaultView,
		Columns:             c.Columns,
		VolumeLeveling:      c.Leveling() != db.LevelingOff,
		VolumeLevelingLevel: c.Leveling(),
		CreatedAt:           c.CreatedAt, UpdatedAt: c.UpdatedAt,
		ItemCount: int(count), TotalSize: size, Kinds: kinds,
		IsOwner: callerUserID != "" && callerUserID == c.OwnerID,
		Role:    role,
	}, nil
}

// dynamicMembershipErr explains why curating a dynamic collection by hand
// is refused rather than accepted and ignored. The rows would go into
// collection_items, which nothing reads for a dynamic collection, so the
// call would look like it worked and the file would never appear.
const dynamicMembershipErr = "this is a saved search; its members come from its criteria. " +
	"Edit the criteria, or freeze it to a static collection to curate by hand."

// savedQueryKeys are the search params a dynamic collection may store.
//
// It is the server's copy of the web UI's URL_KEYS allow-list (plus the
// multi-library `libraries` and an optional `limit`), and deliberately the
// same vocabulary: a saved search is the query string of a browse URL, so
// anything that can be linked can be saved and vice versa.
//
// Excluded on purpose: `offset` and `seed` are transient session state,
// `with_kinds` is a caller's rendering choice, and `has_gps` is an
// internal probe, not a user-facing filter.
var savedQueryKeys = map[string]bool{
	"q": true, "library": true, "libraries": true, "path_prefix": true,
	"path": true, "genre": true, "album": true, "album_artist": true,
	"artist": true, "comment": true, "keyword": true, "min_rating": true,
	"missing": true, "bbox": true, "kind": true, "date_from": true,
	"date_to": true, "min_duration": true, "max_duration": true,
	"sort": true, "order": true, "limit": true,
	"has_chapters": true, "has_subtitles": true, "codec": true,
}

// parseSavedQuery turns a stored saved search into a search.Query.
//
// The stored form is a JSON object of wire params — the same names and the
// same string values the URL and /api/search use — so this routes through
// filterQuery rather than reimplementing the parse. One parser means a
// saved search that validates is a saved search that runs, and a filter
// added to the API reaches saved searches without a second edit.
func parseSavedQuery(raw string) (search.Query, error) {
	if strings.TrimSpace(raw) == "" {
		return search.Query{}, errors.New("a dynamic collection needs search criteria")
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return search.Query{}, errors.New("query must be a JSON object of search params")
	}
	v := url.Values{}
	for k, val := range m {
		if !savedQueryKeys[k] {
			return search.Query{}, fmt.Errorf("unknown search param %q", k)
		}
		if val != "" {
			v.Set(k, val)
		}
	}
	if len(v) == 0 {
		return search.Query{}, errors.New("a dynamic collection needs at least one filter")
	}
	q, err := filterQuery(v)
	if err != nil {
		return search.Query{}, err
	}
	// sort/order/limit are not part of filterQuery (they are paging and
	// presentation, which every endpoint decides for itself) but they are
	// part of a saved search's definition, so they are parsed here against
	// the same allow-list /api/search validates against.
	if sort := v.Get("sort"); sort != "" {
		if _, ok := search.SortKeys[sort]; !ok && sort != search.SortRandom {
			return search.Query{}, fmt.Errorf("unknown sort %q", sort)
		}
		q.Sort = sort
	}
	q.Desc = v.Get("order") == "desc"
	if l := v.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 0 {
			return search.Query{}, errors.New("limit must be a non-negative integer")
		}
		q.Limit = n
	}
	return q, nil
}

// dynamicQuery builds the access-controlled query behind a dynamic
// collection. A nil query with a nil error means "this caller can read
// nothing" — distinct from an unrestricted query, which is what an empty
// Libraries slice would otherwise compile to.
func (s *Server) dynamicQuery(ctx context.Context, id identity, c *db.Collection) (*search.Query, error) {
	q, err := parseSavedQuery(c.Query)
	if err != nil {
		return nil, err
	}
	libs, err := s.readableLibraries(ctx, id)
	if err != nil {
		return nil, err
	}
	if !id.admin && len(libs) == 0 {
		return nil, nil
	}
	q.Libraries = libs
	return &q, nil
}

// collectionMembership validates a requested membership mode.
func collectionMembership(m string) (string, error) {
	switch strings.TrimSpace(m) {
	case "", db.MembershipStatic:
		return db.MembershipStatic, nil
	case db.MembershipDynamic:
		return db.MembershipDynamic, nil
	default:
		return "", fmt.Errorf("unknown membership %q; want %q or %q",
			m, db.MembershipStatic, db.MembershipDynamic)
	}
}

// syncMaxBitrates are the audio sync bitrate caps a collection may set, in
// the exact ffmpeg -b:a form the transcode path will pass straight through
// — one string representation of a cap, not a preset name mapped to one
// (contrast internal/convert.Quality, whose "low"/"medium"/"high" are
// semantic labels; a cap's labels *are* its bitrates, so there is nothing
// to name).
var syncMaxBitrates = []string{"96k", "128k", "160k", "192k"}

// syncMaxBitrate validates a requested sync bitrate cap: it must be empty
// (no cap) or one of syncMaxBitrates, and a non-empty value is only valid
// on an audio or mixed collection — a mixed collection can hold audio, and
// the cap is applied per file (stampSyncVariants gates on each result's own
// kind), so only its audio members are touched. It has no meaning for a
// video or photo collection, and silently storing it on a type that never
// reads it would look like it took effect when it never could.
func syncMaxBitrate(collType, s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if !slices.Contains(syncMaxBitrates, s) {
		return "", fmt.Errorf("unknown sync_max_bitrate %q (want one of %s, or empty for no cap)",
			s, strings.Join(syncMaxBitrates, ", "))
	}
	if collType != string(config.MediaTypeAudio) && collType != string(config.MediaTypeMixed) {
		return "", fmt.Errorf("sync_max_bitrate is only valid on an audio or mixed collection, not %s", collType)
	}
	return s, nil
}

// setVolumeLeveling applies a requested volume_leveling and/or
// volume_leveling_level to c; nil leaves a field out. The boolean is what older
// clients write: true keeps a level that is already on, so they cannot turn
// "stronger" into "normal" by sending back what they read.
//
// Turning it on is refused for a collection that is not audio-only, which never
// levels; "off" there changes nothing and is accepted, so a client can send
// back what it read.
func setVolumeLeveling(c *db.Collection, on *bool, level *string) error {
	want := c.Leveling()
	if on != nil {
		switch {
		case !*on:
			want = db.LevelingOff
		case want == db.LevelingOff:
			want = db.LevelingNormal
		}
	}
	if level != nil {
		switch *level {
		case db.LevelingOff, db.LevelingNormal, db.LevelingStronger:
		default:
			return fmt.Errorf("unknown volume_leveling_level %q (want off, normal or stronger)", *level)
		}
		if on != nil && *on != (*level != db.LevelingOff) {
			return fmt.Errorf("volume_leveling %t and volume_leveling_level %q disagree", *on, *level)
		}
		want = *level
	}
	if c.Type != string(config.MediaTypeAudio) {
		if want != db.LevelingOff {
			return fmt.Errorf("volume leveling is only valid on an audio collection, not %s", c.Type)
		}
		return nil
	}
	c.VolumeLevelingLevel = want
	return nil
}

// syncTranscodeVideoValues are the sync_transcode_video modes a collection
// may set. "transcode" is also what "" (unset) means — spelled out as an
// explicit value too, rather than only ever being implied, so a client that
// wants to restate the default after a user has changed it away can PATCH
// back to it by name instead of by clearing the field.
var syncTranscodeVideoValues = []string{"transcode", "skip", "original"}

// syncTranscodeVideo validates a requested sync-transcode mode: it must be
// empty (the default, "transcode") or one of syncTranscodeVideoValues, and a
// non-empty value is only valid on a video or mixed collection — the mode
// has no meaning for a photo or audio collection's members, and silently
// storing it on a type that never reads it would look like it took effect
// when it never could. Mirrors syncMaxBitrate's three rules exactly.
func syncTranscodeVideo(collType, s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if !slices.Contains(syncTranscodeVideoValues, s) {
		return "", fmt.Errorf("unknown sync_transcode_video %q (want one of %s, or empty for the default)",
			s, strings.Join(syncTranscodeVideoValues, ", "))
	}
	if collType != string(config.MediaTypeVideo) && collType != string(config.MediaTypeMixed) {
		return "", fmt.Errorf("sync_transcode_video is only valid on a video or mixed collection, not %s", collType)
	}
	return s, nil
}

// defaultView validates a requested collection default view: it must be
// empty (fall back to the type default) or one of config.ValidViews for
// collType. Mirrors syncTranscodeVideo's three rules, except every media
// type accepts all three views (config.ValidViews(t) always has three
// entries), so there is no type it is invalid on the way there is for
// syncMaxBitrate and syncTranscodeVideo — only the value itself is closed.
func defaultView(collType, s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	valid := config.ValidViews(config.MediaType(collType))
	if !slices.Contains(valid, s) {
		return "", fmt.Errorf("unknown default_view %q (want one of %s, or empty for the type default)",
			s, strings.Join(valid, ", "))
	}
	return s, nil
}

// columns validates a requested collection column selection: every key
// must be one of config.ValidColumnKeys for collType — the exact set a
// library's own Columns is validated against (config.ValidateLibrary),
// reused here rather than re-derived. An empty selection is always valid
// (it means "use the per-type default", same as a library's). Unlike
// syncMaxBitrate/syncTranscodeVideo there is no type this rejects
// wholesale — every type has *some* valid columns — only an individual
// unknown key is rejected.
func columns(collType string, keys []string) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	valid := config.ValidColumnKeys(config.MediaType(collType))
	for _, key := range keys {
		if !valid[key] {
			return nil, fmt.Errorf("column %q is not valid for %s collections", key, collType)
		}
	}
	return keys, nil
}

// handleCollectionsList answers the sidebar's cheap plain list by default.
// with_size=1 and with_kinds=1 (independent flags, same convention as
// /api/search's own with_kinds) opt into the live count/size/kind-breakdown
// stats the management page needs — one extra query per collection each,
// so a caller with many collections chooses what it actually needs rather
// than the sidebar paying for both on every render.
func (s *Server) handleCollectionsList(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	withSize := r.URL.Query().Get("with_size") == "1"
	withKinds := r.URL.Query().Get("with_kinds") == "1"
	colls, err := s.store.ListCollectionsVisibleTo(r.Context(), id.userID, id.admin)
	if err != nil {
		s.internalError(w, err)
		return
	}
	out := make([]collectionInfo, 0, len(colls))
	for i := range colls {
		role, err := s.collectionRole(r.Context(), id, &colls[i])
		if err != nil {
			s.internalError(w, err)
			return
		}
		info, err := s.collInfo(r.Context(), id, &colls[i], role, id.userID, withSize, withKinds)
		if err != nil {
			s.internalError(w, err)
			return
		}
		out = append(out, info)
	}
	writeJSON(w, out)
}

// collectionType validates and canonicalizes a requested collection type.
//
// A collection's type names the kinds it accepts, not a kind its members have:
// "mixed" holds video, photo and audio together, which is what a phone camera
// roll needs — its stills and clips are one set to the user even though each
// file still has its own kind. Membership is checked against config.KindsFor,
// so a single-kind collection behaves exactly as before.
func collectionType(t string) (string, error) {
	switch config.NormalizeType(config.MediaType(t)) {
	case config.MediaTypeVideo, config.MediaTypePhoto, config.MediaTypeAudio, config.MediaTypeMixed:
		return string(config.NormalizeType(config.MediaType(t))), nil
	case "":
		return "", fmt.Errorf("type is required")
	default:
		return "", fmt.Errorf("unknown media type %q", t)
	}
}

// kindList renders the kinds a collection accepts, for a rejection message:
// "photo" for a single-kind collection, "video, photo or audio" for mixed.
func kindList(kinds []config.MediaType) string {
	names := make([]string, len(kinds))
	for i, k := range kinds {
		names[i] = string(k)
	}
	switch len(names) {
	case 0:
		return "a known media kind"
	case 1:
		return names[0]
	default:
		return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
	}
}

func (s *Server) handleCollectionCreate(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	if id.userID == "" {
		jsonError(w, http.StatusBadRequest, "no user account for this session")
		return
	}
	var body struct {
		Name               string   `json:"name"`
		Type               string   `json:"type"`
		Membership         string   `json:"membership"`
		Query              string   `json:"query"`
		Ordered            bool     `json:"ordered"`
		Description        string   `json:"description"`
		SyncMaxBitrate     string   `json:"sync_max_bitrate"`
		SyncTranscodeVideo string   `json:"sync_transcode_video"`
		DefaultView        string   `json:"default_view"`
		Columns            []string `json:"columns"`
		VolumeLeveling     *bool    `json:"volume_leveling"`

		VolumeLevelingLevel *string `json:"volume_leveling_level"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		jsonError(w, http.StatusBadRequest, "name is required")
		return
	}
	typ, err := collectionType(body.Type)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	membership, err := collectionMembership(body.Membership)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	query := strings.TrimSpace(body.Query)
	ordered := body.Ordered
	if membership == db.MembershipDynamic {
		// Validate through the same parser that will run it, so a saved
		// search can never be stored in a state that 500s on read.
		if _, err := parseSavedQuery(query); err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		// A dynamic collection has no positions to order by; its order is
		// the saved sort. Accepting `ordered` here would store a flag that
		// nothing reads and that the UI would then show.
		ordered = false
	} else if query != "" {
		jsonError(w, http.StatusBadRequest, "query is only valid on a dynamic collection")
		return
	}
	bitrateCap, err := syncMaxBitrate(typ, body.SyncMaxBitrate)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	transcodeMode, err := syncTranscodeVideo(typ, body.SyncTranscodeVideo)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	view, err := defaultView(typ, body.DefaultView)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	cols, err := columns(typ, body.Columns)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := time.Now().Unix()
	c := db.Collection{
		OwnerID: id.userID, Name: name, Type: typ,
		Membership: membership, Query: query, Ordered: ordered,
		Description: strings.TrimSpace(body.Description), SyncMaxBitrate: bitrateCap,
		SyncTranscodeVideo: transcodeMode, DefaultView: view, Columns: cols,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := setVolumeLeveling(&c, body.VolumeLeveling, body.VolumeLevelingLevel); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.store.CreateCollection(r.Context(), &c); err != nil {
		if errors.Is(err, db.ErrDuplicateName) {
			jsonError(w, http.StatusConflict, "you already have a collection named "+name)
			return
		}
		s.internalError(w, err)
		return
	}
	info, err := s.collInfo(r.Context(), id, &c, collRoleOwner, id.userID, true, false)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, info)
}

func (s *Server) handleCollectionGet(w http.ResponseWriter, r *http.Request) {
	c, role := s.collectionWithRole(w, r, collRoleRank(collRoleViewer))
	if c == nil {
		return
	}
	info, err := s.collInfo(r.Context(), caller(r), c, role, caller(r).userID, true, false)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, info)
}

func (s *Server) handleCollectionUpdate(w http.ResponseWriter, r *http.Request) {
	c, role := s.collectionWithRole(w, r, collRoleRank(collRoleAdmin))
	if c == nil {
		return
	}
	var body struct {
		Name               *string   `json:"name"`
		Query              *string   `json:"query"`
		Ordered            *bool     `json:"ordered"`
		Description        *string   `json:"description"`
		SyncMaxBitrate     *string   `json:"sync_max_bitrate"`
		SyncTranscodeVideo *string   `json:"sync_transcode_video"`
		DefaultView        *string   `json:"default_view"`
		Columns            *[]string `json:"columns"`
		VolumeLeveling     *bool     `json:"volume_leveling"`

		VolumeLevelingLevel *string `json:"volume_leveling_level"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Name != nil {
		name := strings.TrimSpace(*body.Name)
		if name == "" {
			jsonError(w, http.StatusBadRequest, "name cannot be empty")
			return
		}
		c.Name = name
	}
	// Editing the criteria is the point of a saved search, so query is
	// mutable where type and membership are not.
	if body.Query != nil {
		if !c.IsDynamic() {
			jsonError(w, http.StatusBadRequest, "query is only valid on a dynamic collection")
			return
		}
		q := strings.TrimSpace(*body.Query)
		if _, err := parseSavedQuery(q); err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		c.Query = q
	}
	if body.Ordered != nil {
		if c.IsDynamic() && *body.Ordered {
			jsonError(w, http.StatusBadRequest,
				"a dynamic collection has no positions to order by; its order is the saved sort")
			return
		}
		c.Ordered = *body.Ordered
	}
	if body.Description != nil {
		c.Description = strings.TrimSpace(*body.Description)
	}
	if body.SyncMaxBitrate != nil {
		bitrateCap, err := syncMaxBitrate(c.Type, *body.SyncMaxBitrate)
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		c.SyncMaxBitrate = bitrateCap
	}
	if body.SyncTranscodeVideo != nil {
		transcodeMode, err := syncTranscodeVideo(c.Type, *body.SyncTranscodeVideo)
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		c.SyncTranscodeVideo = transcodeMode
	}
	if body.DefaultView != nil {
		view, err := defaultView(c.Type, *body.DefaultView)
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		c.DefaultView = view
	}
	if body.Columns != nil {
		cols, err := columns(c.Type, *body.Columns)
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		c.Columns = cols
	}
	if err := setVolumeLeveling(c, body.VolumeLeveling, body.VolumeLevelingLevel); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	c.UpdatedAt = time.Now().Unix()
	if err := s.store.SaveCollection(r.Context(), c); err != nil {
		if errors.Is(err, db.ErrDuplicateName) {
			jsonError(w, http.StatusConflict, "you already have a collection named "+c.Name)
			return
		}
		s.internalError(w, err)
		return
	}
	info, err := s.collInfo(r.Context(), caller(r), c, role, caller(r).userID, true, false)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, info)
}

func (s *Server) handleCollectionDelete(w http.ResponseWriter, r *http.Request) {
	c, _ := s.collectionWithRole(w, r, collRoleRank(collRoleOwner))
	if c == nil {
		return
	}
	if err := s.store.DeleteCollection(r.Context(), c.ID); err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// handleCollectionFreeze converts a dynamic collection to static IN PLACE:
// its saved search is resolved once, in full, and the result is written as
// ordered collection_items; `query` is kept but from this point on is inert
// provenance, never re-run. One-way — there is no un-freeze endpoint, and
// none should exist (see the collection-enhancements plan for why the
// reverse is not meaningful).
//
// It is its own action rather than a PATCH field on purpose: membership is
// immutable in SaveCollection, and this is one-way and destructive-ish, so
// it should look like it rather than hide inside a partial update.
//
// Owner-only. dynamicQuery resolves through the CALLER's readable
// libraries — access control folded into the query itself — so anyone
// narrower than the owner (a collection-admin grantee, say) would freeze
// their own reduced view, silently and permanently. Requiring the owner
// makes "whose view gets frozen" a non-question rather than a hazard.
func (s *Server) handleCollectionFreeze(w http.ResponseWriter, r *http.Request) {
	c, _ := s.collectionWithRole(w, r, collRoleRank(collRoleOwner))
	if c == nil {
		return
	}
	if !c.IsDynamic() {
		jsonError(w, http.StatusConflict, "this collection is already static")
		return
	}
	id := caller(r)
	q, err := s.dynamicQuery(r.Context(), id, c)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "this saved search is not valid: "+err.Error())
		return
	}
	var fileIDs []string
	if q != nil { // nil means the owner can currently read no library at all
		// The whole set, in the saved sort/order (search.Run applies
		// q.Sort/q.Desc), honouring the saved limit — q.Limit is part of
		// the saved search's own definition ("top 100 by rating") — and
		// never a page: q.Offset is left at its zero value.
		results, _, err := search.Run(r.Context(), s.store, *q)
		if err != nil {
			s.internalError(w, err)
			return
		}
		fileIDs = make([]string, len(results))
		for i, res := range results {
			fileIDs[i] = res.ID
		}
	}
	if err := s.store.FreezeCollection(r.Context(), c.ID, fileIDs); err != nil {
		s.internalError(w, err)
		return
	}
	c.Membership = db.MembershipStatic
	c.UpdatedAt = time.Now().Unix()
	info, err := s.collInfo(r.Context(), id, c, collRoleOwner, id.userID, true, false)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, info)
}

// invalidSavedQueryError marks a dynamic collection whose stored query no
// longer parses, so resolveCollectionMembers's caller can tell "the saved
// search itself is broken" (400) from any other failure (500) without the
// two resolution paths re-implementing that distinction separately.
type invalidSavedQueryError struct{ err error }

func (e *invalidSavedQueryError) Error() string { return e.err.Error() }
func (e *invalidSavedQueryError) Unwrap() error { return e.err }

// resolveCollectionMembers returns a collection's member files in order —
// collection_items position for a static collection, a fresh run of the
// saved search for a dynamic one — with the same per-caller read filtering
// and optional random shuffle handleCollectionItems has always applied.
// handleCollectionItems and handleCollectionExport are its two callers: the
// first serves the result as /api/search's envelope, the second wraps it in
// an export document, but which files count as "the collection's members"
// must not fork between the two call sites.
//
// Access control for a dynamic collection is in the saved query's WHERE
// clause rather than a post-filter loop, so there is no canRead pass there:
// the query cannot return a row from a library the caller could not read in
// the first place. A shuffle is handed to SQLite (search.SortRandom + seed,
// via tc_shuffle) for the same reason. The static path filters and sorts in
// Go only because it already holds the whole member list.
func (s *Server) resolveCollectionMembers(r *http.Request, c *db.Collection, shuffled bool, seed int64) ([]search.Result, error) {
	if c.IsDynamic() {
		q, err := s.dynamicQuery(r.Context(), caller(r), c)
		if err != nil {
			return nil, &invalidSavedQueryError{err}
		}
		if q == nil { // caller can read no library at all
			return []search.Result{}, nil
		}
		if shuffled {
			q.Sort = search.SortRandom
			q.Seed = seed
			q.Desc = false
		}
		results, _, err := search.Run(r.Context(), s.store, *q)
		if err != nil {
			return nil, err
		}
		if results == nil {
			results = []search.Result{}
		}
		return results, nil
	}
	items, err := s.store.ListCollectionItems(r.Context(), c.ID)
	if err != nil {
		return nil, err
	}
	out := make([]search.Result, 0, len(items))
	if len(items) == 0 {
		return out, nil
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.FileID
	}
	results, _, err := search.Run(r.Context(), s.store, search.Query{IDs: ids})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]search.Result, len(results))
	for _, res := range results {
		byID[res.ID] = res
	}
	id := caller(r)
	for _, it := range items { // preserve collection order
		res, ok := byID[it.FileID]
		if !ok || !id.canRead(res.Library) {
			continue
		}
		out = append(out, res)
	}
	if shuffled {
		slices.SortFunc(out, func(a, b search.Result) int {
			return cmp.Compare(db.ShuffleKey(a.ID, seed), db.ShuffleKey(b.ID, seed))
		})
	}
	return out, nil
}

// stampSyncVariants populates VariantExt/VariantSize on results in place,
// for a collection with an active sync bitrate cap. On the existing
// envelope — no new endpoint, no paging (see handleCollectionItems' own
// comment on why not) — so this is the only place that ever sets those two
// fields; every other path (plain /api/search, an uncapped collection)
// leaves them absent, which reads as "sync the original" without a client
// needing to know why.
//
// Gated on the RESULT's own kind, not just the collection's type: a
// dynamic collection's type is only as accurate as its saved search (a
// "video" collection whose criteria happen to also match audio files could
// resolve items search.Result.Type == "video"), so trusting c.Type alone
// could stamp a variant onto a file the encoder was never meant to touch.
func stampSyncVariants(out []search.Result, c *db.Collection) {
	if c.SyncMaxBitrate == "" {
		return
	}
	bitrate := synccap.Bitrate(c.SyncMaxBitrate)
	for i := range out {
		if out[i].Type != string(config.MediaTypeAudio) || out[i].Bitrate == nil {
			continue
		}
		sourceBps := *out[i].Bitrate
		if !synccap.ShouldTranscode(bitrate, sourceBps) {
			continue
		}
		ext := synccap.Ext
		size := synccap.EstimatedSize(out[i].Size, sourceBps, bitrate)
		out[i].VariantExt = &ext
		out[i].VariantSize = &size
	}
}

// handleCollectionItems returns a collection's member files in order, in
// the same shape as /api/search. Members whose file has been purged, or
// that live in a library the caller cannot read, are silently omitted (a
// shared collection may span libraries the viewer lacks access to).
//
// sort=random&seed= shuffles instead, using the same seeded ordering as
// /api/search so a playback session over a collection is the same
// (source, seed, index) cursor as one over a search. Membership is
// already returned whole, so the shuffle is applied in Go rather than in
// SQL — db.ShuffleKey is the same hash the SQL function computes.
// Shuffling deliberately overrides the collection's `ordered` flag: the
// caller asked for a random order, and an ordered collection is exactly
// the case where that has to be explicit.
//
// A DYNAMIC collection answers here identically, which is the whole point
// of resolving membership behind this endpoint rather than beside it: the
// response envelope, the auth check and the shuffle contract are the same,
// so every existing consumer — the web UI, the play queue, and the offline
// sync planners on both clients — works on a saved search with no change.
// Only the source of the member list differs: collection_items for a
// static one, a re-run of the saved search for a dynamic one.
//
// The result set is never truncated. Both sync planners compute
// "delete = what I have minus what the server just listed", so a silently
// paged response is indistinguishable from the user having removed those
// files, and would delete them off the device. A saved search may carry
// its own `limit` — that is part of its definition, e.g. "top 100 by
// rating" — but the server imposes none.
func (s *Server) handleCollectionItems(w http.ResponseWriter, r *http.Request) {
	c, _ := s.collectionWithRole(w, r, collRoleRank(collRoleViewer))
	if c == nil {
		return
	}
	q := r.URL.Query()
	shuffled := false
	var seed int64
	switch sort := q.Get("sort"); sort {
	case "":
	case search.SortRandom:
		shuffled = true
		if raw := q.Get("seed"); raw != "" {
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				jsonError(w, http.StatusBadRequest, "seed must be an integer")
				return
			}
			seed = v
		} else {
			seed = newSeed()
		}
	default:
		// The other search sort keys are columns, and this endpoint
		// never runs a caller-sorted query — a static collection orders
		// by membership position, and a dynamic one by its own saved
		// sort, which is part of its definition rather than a per-request
		// choice. Rejecting is better than quietly returning that order
		// under a sort the caller thinks took effect.
		jsonError(w, http.StatusBadRequest,
			fmt.Sprintf("invalid sort %q; collection items support only %q", sort, search.SortRandom))
		return
	}
	out, err := s.resolveCollectionMembers(r, c, shuffled, seed)
	if err != nil {
		var qerr *invalidSavedQueryError
		if errors.As(err, &qerr) {
			jsonError(w, http.StatusBadRequest, "this saved search is not valid: "+qerr.Error())
			return
		}
		s.internalError(w, err)
		return
	}
	stampSyncVariants(out, c)
	// Total is len(out) rather than any query-engine total, matching the
	// static path's own count, so it keeps meaning "what this response
	// contains" for both membership modes — which is how a sync planner
	// reads it. A dynamic collection's unlimited total is deliberately
	// discarded here: it would differ whenever the saved search carries its
	// own limit, and reporting a total larger than the list is exactly the
	// ambiguity that makes a planner delete files.
	writeJSON(w, searchResponse{
		Total: int64(len(out)), Offset: 0, Limit: len(out), Results: out, Seed: seed,
	})
}

// collectionExport is the on-disk shape of GET /api/collections/{id}/export.
// It is not /api/search's envelope: this file is meant to stand alone — read
// by a person, or fed into an importer on a different server, possibly years
// after it was made — so every field a reader needs is spelled out in the
// header rather than assumed known from context the file doesn't carry.
type collectionExport struct {
	Format        string `json:"format"`
	FormatVersion int    `json:"format_version"`
	Name          string `json:"name"`
	Type          string `json:"type"`
	Membership    string `json:"membership"` // "static" | "dynamic", as of export time
	Ordered       bool   `json:"ordered"`
	Description   string `json:"description,omitempty"`
	ExportedAt    string `json:"exported_at"` // RFC 3339, UTC
	ServerVersion string `json:"server_version"`
	// ServerID/ServerName name *which* server produced this file — added
	// beside ServerVersion, additively, once multiple servers made that a
	// real question for a format whose whole purpose is moving a collection
	// between installations. See db.SettingServerID/SettingServerName.
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name"`
	ItemCount  int    `json:"item_count"`
	// CsigNote is written into every export rather than left to whatever
	// document happens to be nearby: this file is the thing an importer
	// (on this server or another) actually reads, so the trap it exists to
	// prevent has to travel with it. See openapi.yaml and
	// TC-0062 for the full account.
	CsigNote string                 `json:"csig_note"`
	Items    []collectionExportItem `json:"items"`
}

// collectionExportItem is one exported member, in collection order.
// Locator fields (id, csig, path, size, library) are what an importer
// matches against; archive fields (title, artist, album) are for the human
// reading the file and are also the matcher's fallback rung once the
// locators go stale — see the priority ladder planned for stage 6's import.
type collectionExportItem struct {
	ID      string `json:"id"`
	Csig    string `json:"csig,omitempty"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Library string `json:"library"`
	Title   string `json:"title,omitempty"`
	Artist  string `json:"artist,omitempty"`
	Album   string `json:"album,omitempty"`
}

// csigExportNote is the csig-instability caveat, embedded verbatim in every
// export so the file explains its own trap to a reader who has never seen
// this code. Keep this in step with the fuller account in openapi.yaml and
// TC-0062.
const csigExportNote = "csig is a bounded content signature (sha256 over this file's size plus its " +
	"first and last 64 KiB), not a stable identity: a server-side metadata edit " +
	"(rating, keywords, chapters) or a format conversion changes it, and it is " +
	"absent below if the file had never been extracted at export time — treat " +
	"absent as \"not known\", never as \"changed\". It is also not unique: a " +
	"library with duplicate bytes can give several files the same csig. Match " +
	"csig together with (library, path) first; fall back to (library, path) " +
	"alone, then path alone, then size plus title/artist/album, before giving " +
	"up. Never overwrite or delete an existing file on a csig match alone."

// handleCollectionExport serves a collection's members as a standalone,
// human-readable JSON document — indented (writeJSONPretty), since this is
// a deliberate, infrequent download rather than steady-state API traffic,
// and the schema is simple enough that a person opening the file in a text
// editor should be able to read it directly — the "as portable as the
// files it points at" half of the tracker item this stage belongs to. It
// walks the same resolveCollectionMembers handleCollectionItems uses, so
// the two never disagree about what a collection's members are, and
// preserves collection order without ever shuffling: order is the data
// for an ordered collection, and re-exporting the same collection twice
// should produce the same file.
func (s *Server) handleCollectionExport(w http.ResponseWriter, r *http.Request) {
	c, _ := s.collectionWithRole(w, r, collRoleRank(collRoleViewer))
	if c == nil {
		return
	}
	results, err := s.resolveCollectionMembers(r, c, false, 0)
	if err != nil {
		var qerr *invalidSavedQueryError
		if errors.As(err, &qerr) {
			jsonError(w, http.StatusBadRequest, "this saved search is not valid: "+qerr.Error())
			return
		}
		s.internalError(w, err)
		return
	}
	items := make([]collectionExportItem, 0, len(results))
	for _, res := range results {
		items = append(items, collectionExportItem{
			ID: res.ID, Csig: res.Csig, Path: res.Path, Size: res.Size, Library: res.Library,
			Title: strv(res.Title), Artist: strv(res.Artist), Album: strv(res.Album),
		})
	}
	serverID, err := s.store.ServerID(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	doc := collectionExport{
		Format: "tidecomb-collection-export", FormatVersion: 1,
		Name: c.Name, Type: c.Type, Membership: c.Membership,
		Ordered: c.Ordered, Description: c.Description,
		ExportedAt: time.Now().UTC().Format(time.RFC3339), ServerVersion: APIVersion,
		ServerID: serverID, ServerName: s.serverName(r.Context()),
		ItemCount: len(items), CsigNote: csigExportNote, Items: items,
	}
	w.Header().Set("Content-Disposition", attachment(exportFilename(c.Name)))
	writeJSONPretty(w, doc)
}

// strv reads a possibly-nil string pointer as the zero value, matching how
// search.Result's optional metadata fields (Title, Artist, Album) are
// represented — set only when the file actually carries that tag.
func strv(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// exportFilename turns a collection's name into a download name: the name
// itself, kept legible, with any path separators (which would otherwise
// fight the browser's save dialog) folded to a dash, and a .json
// extension. attachment() still escapes anything unsafe for the header
// itself — this only keeps the suggested name readable.
func exportFilename(name string) string {
	name = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' {
			return '-'
		}
		return r
	}, strings.TrimSpace(name))
	if name == "" {
		name = "collection"
	}
	return name + ".json"
}

func (s *Server) handleCollectionItemsAdd(w http.ResponseWriter, r *http.Request) {
	c, role := s.collectionWithRole(w, r, collRoleRank(collRoleAdmin))
	if c == nil {
		return
	}
	if c.IsDynamic() {
		jsonError(w, http.StatusConflict, dynamicMembershipErr)
		return
	}
	var body struct {
		FileIDs []string `json:"file_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(body.FileIDs) == 0 {
		jsonError(w, http.StatusBadRequest, "file_ids is required")
		return
	}
	// Validate every file exists, is readable by the caller, and is a kind the
	// collection accepts — before writing any membership.
	results, _, err := search.Run(r.Context(), s.store, search.Query{IDs: body.FileIDs})
	if err != nil {
		s.internalError(w, err)
		return
	}
	found := make(map[string]search.Result, len(results))
	for _, res := range results {
		found[res.ID] = res
	}
	id := caller(r)
	// Kind membership rather than type equality: the same predicate scan uses
	// to decide which files a library admits. For a single-kind collection
	// KindsFor returns one element, so this is exactly the old equality test.
	accepted := config.KindsFor(config.MediaType(c.Type))
	var badType []string
	for _, fid := range body.FileIDs {
		res, ok := found[fid]
		if !ok || !id.canRead(res.Library) {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("unknown or inaccessible file id %q", fid))
			return
		}
		if !config.HasKind(accepted, config.NormalizeType(config.MediaType(res.Type))) {
			badType = append(badType, fid)
		}
	}
	if len(badType) > 0 {
		jsonError(w, http.StatusBadRequest,
			fmt.Sprintf("file(s) are not %s: %s", kindList(accepted), strings.Join(badType, ", ")))
		return
	}
	if err := s.store.AddCollectionItems(r.Context(), c.ID, body.FileIDs); err != nil {
		s.internalError(w, err)
		return
	}
	info, err := s.collInfo(r.Context(), id, c, role, id.userID, true, false)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, info)
}

func (s *Server) handleCollectionItemRemove(w http.ResponseWriter, r *http.Request) {
	c, _ := s.collectionWithRole(w, r, collRoleRank(collRoleAdmin))
	if c == nil {
		return
	}
	if c.IsDynamic() {
		jsonError(w, http.StatusConflict, dynamicMembershipErr)
		return
	}
	if err := s.store.RemoveCollectionItem(r.Context(), c.ID, r.PathValue("file_id")); err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleCollectionItemsReorder(w http.ResponseWriter, r *http.Request) {
	c, _ := s.collectionWithRole(w, r, collRoleRank(collRoleAdmin))
	if c == nil {
		return
	}
	if c.IsDynamic() {
		jsonError(w, http.StatusConflict, dynamicMembershipErr)
		return
	}
	var body struct {
		Order []string `json:"order"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := s.store.ReorderCollectionItems(r.Context(), c.ID, body.Order); err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleCollectionShares(w http.ResponseWriter, r *http.Request) {
	c, _ := s.collectionWithRole(w, r, collRoleRank(collRoleAdmin))
	if c == nil {
		return
	}
	grants, err := s.store.ListGrants(r.Context(), c.ID)
	if err != nil {
		s.internalError(w, err)
		return
	}
	out := make([]collectionShare, 0, len(grants))
	for _, g := range grants {
		share := collectionShare{UserID: g.UserID, Role: g.Role}
		if u, err := s.store.GetUser(r.Context(), g.UserID); err == nil {
			share.Username = u.Username
		}
		out = append(out, share)
	}
	writeJSON(w, out)
}

func (s *Server) handleCollectionShareSet(w http.ResponseWriter, r *http.Request) {
	c, _ := s.collectionWithRole(w, r, collRoleRank(collRoleOwner))
	if c == nil {
		return
	}
	userID := r.PathValue("user_id")
	if userID == c.OwnerID {
		jsonError(w, http.StatusBadRequest, "the owner already has full access")
		return
	}
	var body struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Role != db.RoleAdmin && body.Role != db.RoleViewer {
		jsonError(w, http.StatusBadRequest,
			fmt.Sprintf("role must be %q or %q", db.RoleAdmin, db.RoleViewer))
		return
	}
	u, err := s.store.GetUser(r.Context(), userID)
	if err != nil {
		jsonError(w, http.StatusNotFound, "user not found")
		return
	}
	if err := s.store.SetGrant(r.Context(), c.ID, userID, body.Role); err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, collectionShare{UserID: u.ID, Username: u.Username, Role: body.Role})
}

func (s *Server) handleCollectionShareRemove(w http.ResponseWriter, r *http.Request) {
	c, _ := s.collectionWithRole(w, r, collRoleRank(collRoleOwner))
	if c == nil {
		return
	}
	if err := s.store.DeleteGrant(r.Context(), c.ID, r.PathValue("user_id")); err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
