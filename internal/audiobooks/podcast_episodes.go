package audiobooks

import (
	"context"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// podcastEpisodeFileSQL selects the same track for listings and library totals.
func podcastEpisodeFileSQL(folderScope string, access catalog.AccessFilter) string {
	if ceiling := catalog.MediaFileQualityCeilingSQL("f", access.MaxPlaybackQuality); ceiling != "" {
		folderScope += ` AND ` + ceiling
	}
	return `SELECT f.id, f.file_size, COALESCE(NULLIF(f.precise_duration, 0), f.duration, 0) AS duration,
		       f.file_modified_at, COALESCE(f.probe_updated_at, f.updated_at) AS scanned_at,
		       COALESCE(f.audio_details->'tags'->>'date', f.audio_details->'tags'->>'tyer', f.audio_details->'tags'->>'tye') AS date_tag
		FROM media_files f WHERE f.episode_id = e.content_id AND f.content_id = e.series_id
		AND f.base_type = 'podcast' AND f.missing_since IS NULL AND ` + folderScope + `
		ORDER BY f.id LIMIT 1`
}

// ABS folds accents in the column only when the query itself has none. Its
// substring search treats % and _ as LIKE wildcards and backslashes as text.
func podcastSearchMatch(column, param string) string {
	return `(CASE WHEN ` + param + ` = fold_search_diacritics(` + param + `) THEN fold_search_diacritics(` + column + `)
		ELSE ` + column + ` END) ILIKE '%' || ` + param + ` || '%' ESCAPE ''`
}

// ABS's SQLite genre counts return equal counts in descending binary name order.
const podcastGenreTieOrder = `g.genre COLLATE "C" DESC`

// SearchPodcasts matches the show's title, author or iTunes ID.
// As on the detail route, tag-only shows use the first accessible track.
func (s *ABSMediaStore) SearchPodcasts(ctx context.Context, libraryID int64, term string, limit int, access catalog.AccessFilter) ([]*models.MediaItem, error) {
	args := []any{term, int(libraryID), limit, models.PersonKindAuthor}
	next := len(args) + 1
	scope := audiobookScope(libraryID, access, &args, &next)
	folder := `f.media_folder_id = $2`
	if ceiling := catalog.MediaFileQualityCeilingSQL("f", access.MaxPlaybackQuality); ceiling != "" {
		folder += ` AND ` + ceiling
	}
	author := `COALESCE(
		CASE WHEN pm.content_id IS NOT NULL THEN NULLIF(mi.studios[1], '') END,
		(SELECT string_agg(p.name, ', ' ORDER BY ip.sort_order, p.name)
		 FROM item_people ip JOIN people p ON p.id = ip.person_id WHERE ip.content_id = mi.content_id AND ip.kind = $4),
		track.tags->>'albumartist', track.tags->>'album_artist', track.tags->>'tpe2',
		track.tags->>'artist', track.tags->>'tpe1', track.tags->>'tp1')`
	return s.listAudiobookIDs(ctx, `SELECT mi.content_id FROM media_items mi
		LEFT JOIN podcast_show_matches pm ON pm.content_id = mi.content_id
		LEFT JOIN LATERAL (
			SELECT f.audio_details->'tags' AS tags FROM media_files f
			JOIN episodes e ON e.content_id = f.episode_id AND e.series_id = f.content_id
			WHERE f.content_id = mi.content_id AND f.base_type = 'podcast' AND f.missing_since IS NULL AND `+folder+`
			ORDER BY f.id LIMIT 1
		) track ON true
		WHERE `+scope+` AND (`+podcastSearchMatch("mi.title", "$1")+` OR `+podcastSearchMatch(author, "$1")+`
			OR COALESCE(pm.itunes_id::text, track.tags->>'itunes-id') ILIKE '%' || $1 || '%' ESCAPE '')
		ORDER BY mi.created_at, mi.content_id LIMIT $3`, args, access, libraryID)
}

// Podcast summaries count the same tracks as playback. The first accessible
// track supplies the show tags even when the viewer cannot open another copy.
func (s *ABSMediaStore) hydratePodcastSummaries(ctx context.Context, items []*models.MediaItem, access catalog.AccessFilter, libraryID int64) error {
	var ids []string
	byID := map[string]*models.MediaItem{}
	for _, item := range items {
		if item != nil && item.Type == models.MediaTypePodcast {
			ids = append(ids, item.ContentID)
			byID[item.ContentID] = item
			item.AudiobookFiles = &models.AudiobookFileStats{}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	args := []any{ids}
	next := 2
	folder := absFolderScope("f.media_folder_id", libraryID, access, sqlArgAdder(&args, &next))
	rows, err := s.Pool.Query(ctx, `WITH shows AS (
		SELECT e.series_id, MIN(track.id) AS first_id, COUNT(*) AS episodes, SUM(track.duration) AS duration,
		       COALESCE(SUM(track.file_size), 0)::bigint AS size, MIN(COALESCE(track.file_modified_at, e.created_at)) AS oldest,
		       MAX(COALESCE(track.file_modified_at, e.created_at)) AS newest, MAX(track.scanned_at) AS scanned
		FROM episodes e JOIN LATERAL (`+podcastEpisodeFileSQL(folder, access)+`) track ON true
		WHERE e.series_id = ANY($1) GROUP BY e.series_id)
		SELECT requested.id, COALESCE(s.episodes,0), COALESCE(s.duration,0), COALESCE(s.size,0), s.oldest, s.newest, s.scanned,
		       COALESCE(f.media_folder_id,0), COALESCE(f.observed_root_path, ''), f.audio_details, COALESCE(m.itunes_id,0), m.details
		FROM unnest($1::text[]) AS requested(id)
		LEFT JOIN shows s ON s.series_id = requested.id LEFT JOIN media_files f ON f.id = s.first_id
		LEFT JOIN podcast_show_matches m ON m.content_id = requested.id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var duration float64
		var stats models.AudiobookFileStats
		var oldest, newest, scanned pgtype.Timestamptz
		var collectionID int64
		var details *models.PodcastShowDetails
		if err := rows.Scan(&id, &stats.NumFiles, &duration, &stats.Size, &oldest, &newest,
			&scanned, &stats.MediaFolderID, &stats.RootPath, &stats.PodcastFileDetails, &collectionID, &details); err != nil {
			return err
		}
		stats.OldestModifiedAt, stats.NewestModifiedAt, stats.ScannedAt = oldest.Time, newest.Time, scanned.Time
		if details != nil {
			stats.PodcastMatch = &models.PodcastShow{ID: collectionID, PodcastShowDetails: *details}
		}
		byID[id].AudiobookFiles = &stats
		byID[id].AudiobookDurationSeconds = duration
	}
	return rows.Err()
}

// ListPodcastEpisodes pages episodes before loading file details. A show may
// have thousands of episodes and an episode can have several file versions.
func (s *ABSMediaStore) ListPodcastEpisodes(ctx context.Context, libraryID int64, q abs.PodcastEpisodeQuery, access catalog.AccessFilter) ([]*models.MediaFile, int, error) {
	args := []any{libraryID}
	idx := 2
	scope := audiobookScope(libraryID, access, &args, &idx)
	arg := sqlArgAdder(&args, &idx)
	// Older scans kept the publication date in the file tags only. Bad tags
	// must not prevent paging through the remaining episodes.
	order := `COALESCE(e.air_date, CASE WHEN pg_input_is_valid(chosen.date_tag, 'timestamptz')
		THEN chosen.date_tag::timestamptz END) DESC NULLS LAST, e.created_at DESC`
	join := ""
	switch q.Filter.Kind {
	case abs.FilterRecent:
		scope += ` AND e.created_at >= now() - interval '60 days'`
		// One scan transaction gives the entire batch the same creation time.
		order = `e.created_at DESC, chosen.id DESC`
	case abs.FilterProgress:
		uid, err := strconv.Atoi(q.UserID)
		if err != nil {
			return nil, 0, err
		}
		join = ` LEFT JOIN user_watch_progress wp ON wp.media_item_id = e.content_id
			AND wp.user_id = ` + arg(uid) + ` AND wp.profile_id = ` + arg(q.ProfileID)
		switch q.Filter.Value {
		case abs.ProgressInProgress:
			scope += ` AND wp.position_seconds > 0 AND NOT wp.completed AND NOT wp.hide_from_continue`
			order = `wp.updated_at DESC`
		case abs.ProgressFinished:
			scope += ` AND wp.completed`
			order = `wp.updated_at DESC`
		case abs.ProgressNotFinished:
			scope += ` AND NOT COALESCE(wp.completed, false)`
		}
	}
	if q.Title != nil {
		scope += ` AND ` + podcastSearchMatch("e.title", arg(*q.Title))
		order = `e.created_at, chosen.id`
	}
	rows, err := s.Pool.Query(ctx, `SELECT chosen.id, e.content_id, mi.content_id, COUNT(*) OVER ()
		FROM episodes e JOIN media_items mi ON mi.content_id = e.series_id
		JOIN LATERAL (`+podcastEpisodeFileSQL("f.media_folder_id = $1", access)+`) chosen ON true `+join+`
		WHERE mi.type = 'podcast' AND `+scope+`
		ORDER BY `+order+`, e.content_id LIMIT `+arg(q.Limit)+` OFFSET `+arg(q.Offset), args...)
	if err != nil {
		return nil, 0, err
	}
	type match struct {
		FileID        int
		Episode, Show string
		Total         int
	}
	matches, err := pgx.CollectRows(rows, pgx.RowToStructByPos[match])
	if err != nil || len(matches) == 0 {
		return nil, 0, err
	}
	fileIDs := make([]int, len(matches))
	for i, m := range matches {
		fileIDs[i] = m.FileID
	}
	files, err := s.Files.GetByIDs(ctx, fileIDs)
	if err != nil {
		return nil, 0, err
	}
	grouped := map[string][]*models.MediaFile{}
	for _, f := range files {
		if f.MissingSince == nil && f.MediaFolderID == int(libraryID) {
			grouped[f.ContentID] = append(grouped[f.ContentID], f)
		}
	}
	if err := s.prepareLibraryFiles(ctx, grouped, models.MediaTypePodcast, access); err != nil {
		return nil, 0, err
	}
	byID := map[int]*models.MediaFile{}
	for _, group := range grouped {
		for _, f := range group {
			byID[f.ID] = f
		}
	}
	out := make([]*models.MediaFile, 0, len(matches))
	for _, m := range matches {
		if f := byID[m.FileID]; f != nil && f.EpisodeID == m.Episode && f.ContentID == m.Show {
			out = append(out, f)
		}
	}
	return out, matches[0].Total, nil
}
