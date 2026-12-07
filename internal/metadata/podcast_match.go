package metadata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/titleutil"
)

const PodcastProviderID = "itunes-podcast"

func podcastFromPlugin(details *pluginv1.PodcastDetails, id, title, overview, cover string) *models.PodcastShow {
	if details == nil || strings.TrimSpace(title) == "" {
		return nil
	}
	collection, err := strconv.ParseInt(id, 10, 64)
	if err != nil || collection <= 0 {
		return nil
	}
	show := &models.PodcastShow{ID: collection, DescriptionHTML: details.GetDescriptionHtml(), PodcastShowDetails: models.PodcastShowDetails{
		Title: title, ArtistName: details.GetArtistName(), DescriptionPlain: overview,
		ReleaseDate: details.GetReleaseDate(), Genres: append([]string{}, details.GetGenres()...),
		FeedURL: details.GetFeedUrl(), PageURL: details.GetPageUrl(), Explicit: details.GetExplicit(),
		TrackCount: details.TrackCount,
	}}
	if artist, err := strconv.ParseInt(details.GetArtistId(), 10, 64); err == nil && artist > 0 {
		show.ArtistID = &artist
	}
	if strings.HasPrefix(cover, "https://") || strings.HasPrefix(cover, "http://") {
		show.Cover = &cover
	}
	return show
}

type podcastProvider interface {
	SearchProvider
	MetadataProvider
}

func itunesPodcastProvider(chain []Provider, err error) (podcastProvider, error) {
	if err != nil {
		return nil, err
	}
	for _, p := range chain {
		if provider, ok := p.(podcastProvider); ok && p.Slug() == PodcastProviderID {
			return provider, nil
		}
	}
	return nil, nil
}

func (s *MetadataService) PodcastDirectoryEnabled(ctx context.Context) (bool, error) {
	p, err := itunesPodcastProvider(s.resolveChainCached(ctx, 0, models.MediaTypePodcast))
	return p != nil, err
}

// SearchPodcastDirectory keeps Apple's order. The first hit is also the ABS
// Quick Match; scoring, title deduplication and book author hints do not apply.
func (s *MetadataService) SearchPodcastDirectory(ctx context.Context, folderID int, term, country string) ([]models.PodcastShow, error) {
	p, err := itunesPodcastProvider(s.resolveChainCached(ctx, folderID, models.MediaTypePodcast))
	if err != nil || p == nil {
		return nil, err
	}
	return searchPodcastShows(ctx, p, term, country)
}

func searchPodcastShows(ctx context.Context, p SearchProvider, term, country string) ([]models.PodcastShow, error) {
	results, err := p.Search(ctx, SearchQuery{Title: term, Country: country, ContentType: models.MediaTypePodcast})
	if err != nil {
		return nil, err
	}
	shows := make([]models.PodcastShow, 0, len(results))
	for _, result := range results {
		if result.Podcast != nil {
			shows = append(shows, *result.Podcast)
		}
	}
	return shows, nil
}

// MatchPodcastShows includes unchanged shows from older scans. Select one
// scanned title per local show and release the connection before calling Apple.
func (s *MetadataService) MatchPodcastShows(ctx context.Context, folderID int, scope string) (int, error) {
	p, err := itunesPodcastProvider(s.resolveChainCached(ctx, folderID, models.MediaTypePodcast))
	if err != nil || p == nil {
		return 0, err
	}
	rows, err := s.dbPool.Query(ctx, `SELECT DISTINCT ON (mi.content_id) mi.content_id, COALESCE(NULLIF(f.base_title, ''), mi.title)
		FROM media_files f JOIN media_items mi ON mi.content_id = f.content_id
		JOIN media_folders lib ON lib.id = f.media_folder_id AND lib.enabled
		WHERE mi.type = 'podcast' AND f.media_folder_id = $1 AND f.base_type = 'podcast' AND f.missing_since IS NULL
		  AND (f.file_path = $2 OR f.file_path LIKE $3 ESCAPE '\') AND mi.match_ignored_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM podcast_show_matches m WHERE m.content_id = mi.content_id)
		ORDER BY mi.content_id, f.id`, folderID, scope, pathscope.PrefixLike(scope))
	if err != nil {
		return 0, err
	}
	type scannedShow struct{ ID, Title string }
	local, err := pgx.CollectRows(rows, pgx.RowToStructByPos[scannedShow])
	if err != nil {
		return 0, err
	}
	matched := 0
	for _, item := range local {
		shows, err := searchPodcastShows(ctx, p, item.Title, "")
		if err == nil && len(shows) > 0 {
			var saved bool
			saved, err = s.savePodcastMatch(ctx, item.ID, shows[0], 0, false, false)
			if saved {
				matched++
			}
		}
		if ctx.Err() != nil {
			return matched, ctx.Err()
		}
		if err != nil {
			slog.WarnContext(ctx, "podcast match failed", "content_id", item.ID, "error", logredact.SanitizeURLError(err))
		}
	}
	return matched, nil
}

func (s *MetadataService) processPodcast(ctx context.Context, req ProcessRequest, item *models.MediaItem, resolve chainResolver) (*ProcessResult, error) {
	p, err := itunesPodcastProvider(resolve(models.MediaTypePodcast))
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, ErrMetadataNotFound
	}
	manual := req.Mode == ModeIdentify
	var id, revision int64
	if manual {
		id, err = strconv.ParseInt(req.callerProviderIDs[PodcastProviderID], 10, 64)
		if err != nil || id <= 0 || len(req.callerProviderIDs) != 1 {
			return nil, fmt.Errorf("a podcast match requires one positive iTunes collection ID")
		}
	} else {
		err = s.dbPool.QueryRow(ctx, `SELECT itunes_id, revision FROM podcast_show_matches WHERE content_id = $1`, item.ContentID).Scan(&id, &revision)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	var show *models.PodcastShow
	if id > 0 {
		found, err := p.GetMetadata(ctx, MetadataRequest{ContentType: models.MediaTypePodcast,
			ProviderIDs: map[string]string{PodcastProviderID: strconv.FormatInt(id, 10)}})
		if err != nil {
			return nil, err
		}
		if found != nil && found.Podcast != nil && found.Podcast.ID == id {
			show = found.Podcast
		}
	} else {
		title, err := scanner.NewScannedGroupRepository(s.dbPool).PodcastScanTitle(ctx, parseProcessFolderID(req.FolderID), item.ContentID)
		if err != nil {
			return nil, err
		}
		if title == "" {
			title = item.Title
		}
		results, err := searchPodcastShows(ctx, p, title, "")
		if err != nil {
			return nil, err
		}
		if len(results) != 0 {
			show = &results[0]
		}
	}
	if show == nil {
		return nil, ErrMetadataNotFound
	}
	_, err = s.savePodcastMatch(ctx, item.ContentID, *show, revision, manual, req.resetToProvider)
	// A newer choice winning the race also settles this refresh.
	return &ProcessResult{ContentID: item.ContentID, Updated: err == nil}, err
}

// The parent lock serializes scans, refreshes and curators. A search may
// insert the first match; only a curator may replace a different selection.
func (s *MetadataService) savePodcastMatch(ctx context.Context, contentID string, show models.PodcastShow, expectedRevision int64, manual, reset bool) (bool, error) {
	tx, err := s.dbPool.BeginTx(ctx, catalog.MetadataCurationTxOptions(ctx))
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	types, err := catalog.LockMetadataCurationItems(ctx, tx, contentID)
	if err != nil {
		return false, err
	}
	if types[contentID] != models.MediaTypePodcast {
		return false, catalog.ErrItemNotFound
	}
	items := catalog.NewItemRepository(s.dbPool)
	item, err := items.GetByIDTx(ctx, tx, contentID)
	if err != nil {
		return false, err
	}
	var previous, revision int64
	var ignored bool
	err = tx.QueryRow(ctx, `SELECT COALESCE(m.itunes_id,0), COALESCE(m.revision,0), i.match_ignored_at IS NOT NULL
		FROM media_items i LEFT JOIN podcast_show_matches m USING (content_id) WHERE content_id = $1`, contentID).Scan(&previous, &revision, &ignored)
	if err != nil {
		return false, err
	}
	if !manual && (revision != expectedRevision || ignored) {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO podcast_show_matches(content_id, itunes_id, details) VALUES ($1,$2,$3)
		ON CONFLICT (content_id) DO UPDATE SET itunes_id = EXCLUDED.itunes_id, details = EXCLUDED.details,
		    revision = podcast_show_matches.revision + 1`,
		contentID, show.ID, show.PodcastShowDetails); err != nil {
		return false, err
	}
	upd := podcastMetadataUpdate(item, show, reset, previous != 0 && previous != show.ID)
	if err := items.UpdateMetadataTx(ctx, tx, contentID, &upd); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE media_items SET last_refreshed = now(), refresh_failures = 0 WHERE content_id = $1`, contentID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM metadata_refresh_debt WHERE target_type = 'item' AND content_id = $1`, contentID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	if show.Cover != nil && !artworkSlotLocked(item, ImagePoster) {
		item.PosterSourcePath = *show.Cover
		if upd.PosterPath != nil {
			item.PosterPath = *upd.PosterPath
		}
		if err := s.enqueueItemImages(ctx, item, map[string]string{PodcastProviderID: strconv.FormatInt(show.ID, 10)}, nil); err != nil {
			slog.WarnContext(ctx, "could not queue matched podcast cover", "content_id", contentID, "error", err)
		}
	}
	return true, nil
}

func podcastMetadataUpdate(item *models.MediaItem, show models.PodcastShow, reset, replacing bool) catalog.MetadataUpdate {
	upd := catalog.MetadataUpdate{Status: new("matched")}
	if reset {
		item.LockedFields = []int{}
		upd.LockedFields = &item.LockedFields
	}
	unlocked := func(field MetadataField) bool { return !slices.Contains(item.LockedFields, int(field)) }
	if unlocked(FieldName) {
		upd.Title, upd.SortTitle = &show.Title, new(titleutil.DeriveDefaultSortTitle(show.Title))
	}
	if unlocked(FieldOverview) && (show.DescriptionPlain != "" || replacing || reset) {
		upd.Overview = &show.DescriptionPlain
	}
	if unlocked(FieldGenres) {
		upd.Genres = &show.Genres
	}
	if unlocked(FieldStudios) {
		publishers := []string{}
		if show.ArtistName != "" {
			publishers = append(publishers, show.ArtistName)
		}
		upd.Studios = &publishers
	}
	if unlocked(FieldReleaseDates) {
		date, err := time.Parse(time.RFC3339, show.ReleaseDate)
		if err == nil {
			upd.Year, upd.ReleaseDate = new(date.Year()), new(date.Format(time.DateOnly))
		} else if replacing || reset {
			upd.Year, upd.Clear = new(0), []string{"release_date"}
		}
	}
	if !artworkSlotLocked(item, ImagePoster) {
		if show.Cover != nil && (item.PosterSourcePath != *show.Cover || item.PosterPath == "") {
			upd.PosterPath, upd.PosterSourcePath, upd.PosterThumbhash = show.Cover, show.Cover, new("")
		} else if show.Cover == nil && (replacing || reset) {
			upd.PosterPath, upd.PosterSourcePath, upd.PosterThumbhash = new(""), new(""), new("")
		}
	}
	return upd
}
