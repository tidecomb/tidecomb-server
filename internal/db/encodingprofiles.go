package db

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// EncodingProfile is the storage shape of a server-level video encoding
// profile. Codec and AudioBitrate are stored as plain strings, CRF as a
// plain int, validated against internal/encodeprofile at the server layer
// before they ever reach here — this package just persists them, exactly
// as Collection's SyncMaxBitrate and SyncTranscodeVideo do for their own
// validated types. Codec reached the schema after this table did (an
// empty string reads as encodeprofile.DefaultCodec, h265); CRF replaced a
// "quality" TEXT column (low/medium/high) in the encode UI overhaul
// tracker item (2026-09-22) — see lateEncodingProfileColumns and
// migrateEncodingProfileQualityToCRF in db.go for the upgrade path.
type EncodingProfile struct {
	ID           string
	Name         string
	Codec        string
	CRF          int
	AudioBitrate string
	CreatedAt    int64 // unix seconds
	UpdatedAt    int64 // unix seconds
}

// ErrDuplicateProfileName is returned by CreateEncodingProfile/
// SaveEncodingProfile when another profile already has that name
// (UNIQUE(name) — profiles are server-wide, unlike a collection's
// per-owner name uniqueness).
var ErrDuplicateProfileName = errors.New("an encoding profile with that name already exists")

const encodingProfileCols = "id, name, codec, crf, audio_bitrate, created_at, updated_at"

func scanEncodingProfile(row interface{ Scan(...any) error }) (*EncodingProfile, error) {
	var p EncodingProfile
	if err := row.Scan(&p.ID, &p.Name, &p.Codec, &p.CRF, &p.AudioBitrate, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return nil, err
	}
	return &p, nil
}

// ListEncodingProfiles returns every profile, ordered by name.
func (s *Store) ListEncodingProfiles(ctx context.Context) ([]EncodingProfile, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+encodingProfileCols+" FROM encoding_profiles ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EncodingProfile
	for rows.Next() {
		p, err := scanEncodingProfile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// GetEncodingProfile loads a profile by id (sql.ErrNoRows if absent).
func (s *Store) GetEncodingProfile(ctx context.Context, id string) (*EncodingProfile, error) {
	return scanEncodingProfile(s.db.QueryRowContext(ctx,
		"SELECT "+encodingProfileCols+" FROM encoding_profiles WHERE id = ?", id))
}

// CreateEncodingProfile inserts p, assigning a fresh id if unset. A
// duplicate name returns ErrDuplicateProfileName.
func (s *Store) CreateEncodingProfile(ctx context.Context, p *EncodingProfile) error {
	if p.ID == "" {
		p.ID = NewID()
	}
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO encoding_profiles("+encodingProfileCols+") VALUES(?,?,?,?,?,?,?)",
		p.ID, p.Name, p.Codec, p.CRF, p.AudioBitrate, p.CreatedAt, p.UpdatedAt)
	if IsUniqueViolation(err) {
		return ErrDuplicateProfileName
	}
	return err
}

// SaveEncodingProfile updates a profile's mutable fields (name, codec,
// crf, audio_bitrate) and updated_at. A rename colliding with another
// profile's existing name returns ErrDuplicateProfileName.
func (s *Store) SaveEncodingProfile(ctx context.Context, p *EncodingProfile) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE encoding_profiles SET name = ?, codec = ?, crf = ?, audio_bitrate = ?, updated_at = ? WHERE id = ?",
		p.Name, p.Codec, p.CRF, p.AudioBitrate, p.UpdatedAt, p.ID)
	if IsUniqueViolation(err) {
		return ErrDuplicateProfileName
	}
	return err
}

// DeleteEncodingProfile removes a profile. It does not clear a settings
// row pointing at it as the default — see SettingDefaultEncodingProfile;
// that is the server layer's job, done in the same request as the delete.
func (s *Store) DeleteEncodingProfile(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM encoding_profiles WHERE id = ?", id)
	return err
}

// seededEncodingProfile is one row of decision 5's four built-in encoding
// profiles: seed once via SettingEncodingProfilesSeeded (see
// seedEncodingProfilesOnce), never resurrected once deleted, never reset
// once edited. defaultProfile marks the one seedEncodingProfilesOnce also
// points SettingDefaultEncodingProfile at.
var seededEncodingProfiles = []struct {
	name, codec, audioBitrate string
	crf                       int
	defaultProfile            bool
}{
	{"H.265 (high)", "h265", "192k", 24, false},
	{"H.265 (medium)", "h265", "160k", 28, true},
	{"H.265 (low)", "h265", "128k", 32, false},
	{"H.264 (medium)", "h264", "160k", 24, false},
	// "H.265 (high)" and "H.264 (medium)" sharing CRF 24 is coincidental,
	// not a bug — an x265 CRF is not an x264 CRF (encodeprofile's own
	// package doc); the three h265 tiers are evenly spaced, +4 CRF per
	// step, rather than the retired enum's uneven 22/28/32.
	//
	// audioBitrate follows the tier word in its own name, not the codec:
	// high/medium/low map to 192k/160k/128k, so "H.264 (medium)" gets
	// 160k (the "medium" tier's number) alongside "H.265 (medium)", the
	// same way "H.265 (high)" and "H.264 (medium)" coincidentally share a
	// CRF above — a corrected misinterpretation of decision 5, which
	// originally seeded all four at a flat 192k.
}

// seedEncodingProfilesOnce writes the four built-in profiles above and
// points default_encoding_profile at "H.265 (medium)", but only the first
// time this database has ever been opened by a server new enough to know
// about them — gated by the one-time SettingEncodingProfilesSeeded marker,
// never a row-count check, so a user who deletes some or all of the four
// (or repoints/clears the default afterward) is never overwritten on a
// later restart. Called from ensureSchema, after controlPlaneSchemaSQL has
// created encoding_profiles (fresh database) or reconcileEncodingProfiles
// has already migrated an existing one to the crf column (upgrade) — this
// runs unconditionally on any database that predates the marker, seeding
// the four alongside whatever profiles that database already has, exactly
// once.
func (s *Store) seedEncodingProfilesOnce(ctx context.Context) error {
	seeded, err := s.Setting(ctx, SettingEncodingProfilesSeeded)
	if err != nil {
		return err
	}
	if seeded == "1" {
		return nil
	}
	now := time.Now().Unix()
	var defaultID string
	for _, sp := range seededEncodingProfiles {
		p := &EncodingProfile{
			Name: sp.name, Codec: sp.codec, CRF: sp.crf, AudioBitrate: sp.audioBitrate,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := s.CreateEncodingProfile(ctx, p); err != nil {
			return fmt.Errorf("seeding encoding profile %q: %w", sp.name, err)
		}
		if sp.defaultProfile {
			defaultID = p.ID
		}
	}
	if err := s.SetDefaultEncodingProfile(ctx, defaultID); err != nil {
		return err
	}
	return s.SetSetting(ctx, SettingEncodingProfilesSeeded, "1")
}
