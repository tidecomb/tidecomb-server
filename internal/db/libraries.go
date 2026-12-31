package db

import (
	"context"
	"encoding/json"

	"github.com/tidecomb/tidecomb-server/internal/config"
)

// libraryConfigCols are the configuration columns of the libraries table
// (the stats columns file_count/total_size/last_scan are managed
// separately by the scan).
const libraryConfigCols = "id, name, path, type, structure, columns, default_view, default_sort, default_sort_dir, convert_quality, diagnostics, " +
	"scan_schedule, log_schedule, log_max_age, log_max_entries, usage_stats, upload_placement, inbox_path, folder_browsing, backfill_date, thumb_time, embed_default_thumbnail, " +
	"hover_preview, hover_preview_frames, hover_preview_width, hover_preview_interval_ms, chapter_thumbnails, chapter_thumbnail_offset"

func scanLibraryConfig(row interface{ Scan(...any) error }) (*config.Library, error) {
	var l config.Library
	var columns string
	if err := row.Scan(&l.ID, &l.Name, &l.Path, &l.Type, &l.Structure, &columns, &l.DefaultView, &l.DefaultSort, &l.DefaultSortDir, &l.ConvertQuality, &l.Diagnostics,
		&l.ScanSchedule, &l.LogSchedule, &l.LogMaxAge, &l.LogMaxEntries, &l.UsageStats, &l.UploadPlacement, &l.InboxPath, &l.FolderBrowsing, &l.BackfillDate, &l.ThumbTime,
		&l.EmbedDefaultThumbnail, &l.HoverPreview, &l.HoverPreviewFrames, &l.HoverPreviewWidth, &l.HoverPreviewIntervalMS,
		&l.ChapterThumbnails, &l.ChapterThumbnailOffset); err != nil {
		return nil, err
	}
	if columns != "" {
		if err := json.Unmarshal([]byte(columns), &l.Columns); err != nil {
			return nil, err
		}
	}
	return &l, nil
}

// encodeColumns serializes a library's column selection for storage. An
// empty selection stores as "" (meaning "use the per-type default").
func encodeColumns(cols []string) (string, error) {
	if len(cols) == 0 {
		return "", nil
	}
	b, err := json.Marshal(cols)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ListLibraries returns every library definition, ordered by name.
func (s *Store) ListLibraries(ctx context.Context) ([]config.Library, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+libraryConfigCols+" FROM libraries ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []config.Library
	for rows.Next() {
		l, err := scanLibraryConfig(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// GetLibrary loads a library definition by id (sql.ErrNoRows if absent).
func (s *Store) GetLibrary(ctx context.Context, id string) (*config.Library, error) {
	return scanLibraryConfig(s.db.QueryRowContext(ctx,
		"SELECT "+libraryConfigCols+" FROM libraries WHERE id = ?", id))
}

// CreateLibrary inserts a new library definition (id is caller-supplied).
// A duplicate id returns an error for which IsUniqueViolation is true.
func (s *Store) CreateLibrary(ctx context.Context, l *config.Library) error {
	cols, err := encodeColumns(l.Columns)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		"INSERT INTO libraries("+libraryConfigCols+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		l.ID, l.Name, l.Path, l.Type, l.Structure, cols, l.DefaultView, l.DefaultSort, l.DefaultSortDir, l.ConvertQuality, l.Diagnostics,
		l.ScanSchedule, l.LogSchedule, l.LogMaxAge, l.LogMaxEntries, l.UsageStats, l.UploadPlacement, l.InboxPath, l.FolderBrowsing, l.BackfillDate, l.ThumbTime,
		l.EmbedDefaultThumbnail, l.HoverPreview, l.HoverPreviewFrames, l.HoverPreviewWidth, l.HoverPreviewIntervalMS,
		l.ChapterThumbnails, l.ChapterThumbnailOffset)
	return err
}

// SaveLibrary updates a library's configuration, leaving its scan stats
// untouched.
func (s *Store) SaveLibrary(ctx context.Context, l *config.Library) error {
	cols, err := encodeColumns(l.Columns)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		"UPDATE libraries SET name = ?, path = ?, type = ?, structure = ?, columns = ?, default_view = ?, default_sort = ?, default_sort_dir = ?, convert_quality = ?, diagnostics = ?, "+
			"scan_schedule = ?, log_schedule = ?, log_max_age = ?, log_max_entries = ?, usage_stats = ?, upload_placement = ?, inbox_path = ?, folder_browsing = ?, backfill_date = ?, thumb_time = ?, embed_default_thumbnail = ?, "+
			"hover_preview = ?, hover_preview_frames = ?, hover_preview_width = ?, hover_preview_interval_ms = ?, "+
			"chapter_thumbnails = ?, chapter_thumbnail_offset = ? WHERE id = ?",
		l.Name, l.Path, l.Type, l.Structure, cols, l.DefaultView, l.DefaultSort, l.DefaultSortDir, l.ConvertQuality, l.Diagnostics,
		l.ScanSchedule, l.LogSchedule, l.LogMaxAge, l.LogMaxEntries, l.UsageStats, l.UploadPlacement, l.InboxPath, l.FolderBrowsing, l.BackfillDate, l.ThumbTime,
		l.EmbedDefaultThumbnail, l.HoverPreview, l.HoverPreviewFrames, l.HoverPreviewWidth, l.HoverPreviewIntervalMS,
		l.ChapterThumbnails, l.ChapterThumbnailOffset, l.ID)
	return err
}

// DeleteLibrary removes a library definition and the now-orphaned file
// index rows for that library, in one transaction.
func (s *Store) DeleteLibrary(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM files WHERE library = ?", id); err != nil {
		return err
	}
	// No FK does this for us (see the schema comment on library_events), so
	// the diagnostics history has to be purged by hand or it outlives the
	// library it describes.
	if _, err := tx.ExecContext(ctx, "DELETE FROM library_events WHERE library = ?", id); err != nil {
		return err
	}
	// Same reasoning for the scheduler's run state: with no FK it would
	// outlive the library and then be inherited by a library later created
	// with the same id, which would read as "already scanned recently".
	if _, err := tx.ExecContext(ctx, "DELETE FROM job_runs WHERE scope = ?", id); err != nil {
		return err
	}
	// And the daily rollup: same reason, same lack of an FK on purpose.
	if _, err := tx.ExecContext(ctx, "DELETE FROM library_daily WHERE library = ?", id); err != nil {
		return err
	}
	// In-flight uploads, for the same no-FK reason. The staged bytes under
	// <library>/.tc-staging go with the library's directory tree, which is
	// the caller's business; what must not survive is a session pointing at
	// a library that no longer exists, which a later library reusing the id
	// would inherit as a resumable upload of someone else's file.
	if _, err := tx.ExecContext(ctx, "DELETE FROM upload_sessions WHERE library = ?", id); err != nil {
		return err
	}
	// Device tokens scoped to this library, for the same reason: a later
	// library reusing the id would otherwise inherit a live credential
	// someone minted for a different one.
	if _, err := tx.ExecContext(ctx, "DELETE FROM device_tokens WHERE library = ?", id); err != nil {
		return err
	}
	// Artwork lookup results, same no-FK reason: a library later created
	// with the same id must not inherit decisions about files it never had.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM artwork_lookup_files WHERE lookup_id IN (SELECT id FROM artwork_lookups WHERE library = ?)`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM artwork_lookups WHERE library = ?", id); err != nil {
		return err
	}
	// Finished-job history, same no-FK reason. A batch pass that also
	// touched another library goes too: it can no longer be shown to anyone
	// but a global admin (canSeeJob needs read access to every library it
	// names), and it describes work on files that are no longer indexed.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM job_history WHERE library = ?
		   OR EXISTS (SELECT 1 FROM json_each(job_history.libraries) WHERE value = ?)`, id, id); err != nil {
		return err
	}
	if err := deleteOrphanJobLogs(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM libraries WHERE id = ?", id); err != nil {
		return err
	}
	return tx.Commit()
}

// LibraryStats returns the per-library stats (id, name, and scan counters).
func (s *Store) LibraryStats(ctx context.Context) ([]Library, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id, name, file_count, total_size, last_scan, "+
			"trash_bytes, trash_files, trash_measured, "+
			"staging_bytes, staging_files, staging_measured, "+
			"temp_bytes, temp_files, temp_measured FROM libraries")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Library
	for rows.Next() {
		var l Library
		var lastScan *int64
		if err := rows.Scan(&l.ID, &l.Name, &l.FileCount, &l.TotalSize, &lastScan,
			&l.TrashBytes, &l.TrashFiles, &l.TrashMeasured,
			&l.StagingBytes, &l.StagingFiles, &l.StagingMeasured,
			&l.TempBytes, &l.TempFiles, &l.TempMeasured); err != nil {
			return nil, err
		}
		l.LastScan = lastScan
		out = append(out, l)
	}
	return out, rows.Err()
}

// UpdateLibraryStats writes a library's scan counters, leaving its
// configuration untouched. The library row must already exist (created
// via CreateLibrary); a missing row is a no-op.
func (s *Store) UpdateLibraryStats(ctx context.Context, l Library) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE libraries SET file_count = ?, total_size = ?, last_scan = ? WHERE id = ?`,
		l.FileCount, l.TotalSize, l.LastScan, l.ID)
	return err
}

// UpdateTrashStats writes a library's measured trash size.
//
// Separate from UpdateLibraryStats because the two are measured at different
// moments and can fail independently: a scan can complete perfectly on a
// library whose trash directory has become unreadable, and losing the scan's
// numbers because of that would be the wrong trade.
func (s *Store) UpdateTrashStats(ctx context.Context, id string, bytes, files, measured int64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE libraries SET trash_bytes = ?, trash_files = ?, trash_measured = ?
		WHERE id = ?`, bytes, files, measured, id)
	return err
}

// UpdateStagingStats writes a library's measured .tc-staging size. Same
// separation from UpdateLibraryStats/UpdateTrashStats as those two: measured
// independently by temp_sweep, so a failure measuring it must not cost the
// scan's or the trash's own numbers.
func (s *Store) UpdateStagingStats(ctx context.Context, id string, bytes, files, measured int64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE libraries SET staging_bytes = ?, staging_files = ?, staging_measured = ?
		WHERE id = ?`, bytes, files, measured, id)
	return err
}

// UpdateTempStats writes a library's measured resting remux-temp size.
func (s *Store) UpdateTempStats(ctx context.Context, id string, bytes, files, measured int64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE libraries SET temp_bytes = ?, temp_files = ?, temp_measured = ?
		WHERE id = ?`, bytes, files, measured, id)
	return err
}
