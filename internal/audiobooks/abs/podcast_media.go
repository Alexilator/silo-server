package abs

import (
	"cmp"
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

const podcastDownloads = "downloads"

// PodcastEpisodeQuery selects the files for a shelf, a title search or the
// recent-episodes page. Progress belongs to the episode, not to the show.
type PodcastEpisodeQuery struct {
	UserID, ProfileID string
	Title             *string
	Filter            Filter
	Limit, Offset     int
}

type episodeItem struct {
	show    *models.MediaItem
	episode podcastEpisode
}

func (h *Handler) podcastEpisodePage(ctx context.Context, lib AudiobookLibrary, access catalog.AccessFilter, q PodcastEpisodeQuery) ([]episodeItem, int, error) {
	access = accessInLibrary(access, lib.ID)
	files, total, err := h.deps.MediaStore.ListPodcastEpisodes(ctx, lib.ID, q, access)
	if err != nil || len(files) == 0 {
		return nil, total, err
	}
	ids := make([]string, 0, len(files))
	seen := map[string]bool{}
	for _, file := range files {
		if !seen[file.ContentID] {
			ids = append(ids, file.ContentID)
			seen[file.ContentID] = true
		}
	}
	shows, err := h.libraryItemsByIDs(ctx, ids, access)
	if err != nil {
		return nil, 0, err
	}
	out := make([]episodeItem, 0, len(files))
	for _, file := range files {
		show := shows[file.ContentID]
		if show == nil || show.Type != models.MediaTypePodcast || file.PodcastEpisode == nil || file.PodcastEpisode.SeriesID != show.ContentID {
			continue
		}
		out = append(out, episodeItem{
			show: show, episode: episodeFromFile(show.ContentID, file.ObservedRootPath, file),
		})
	}
	return out, total, nil
}

// handleRecentEpisodes returns expanded, unfinished episodes with their podcast metadata.
func (h *Handler) handleRecentEpisodes(w http.ResponseWriter, r *http.Request) {
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}
	if lib.MediaType() != models.MediaTypePodcast {
		writeLibraryText(w, http.StatusNotFound, "Not Found")
		return
	}
	a, _ := absAuthFrom(r)
	limit, page := libraryPaging(r.URL.Query())
	episodes := []map[string]any{}
	if offset, ok := pageOffset(page, limit); ok && limit > 0 {
		items, _, err := h.podcastEpisodePage(r.Context(), lib, access, PodcastEpisodeQuery{
			UserID: a.UserID, ProfileID: a.ProfileID, Filter: Filter{Kind: FilterProgress, Value: ProgressNotFinished}, Limit: limit, Offset: offset,
		})
		if err != nil {
			absError(w, r, http.StatusInternalServerError, "list recent episodes", err)
			return
		}
		for _, it := range items {
			ep := toWireMap(it.episode)
			show := siloItemToLibraryItem(it.show, lib, "")
			ep["libraryId"], ep[models.MediaTypePodcast] = show.LibraryID, show.Media.podcast.old(show.ID)
			episodes = append(episodes, ep)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"episodes": episodes, "limit": limit, "page": page})
}

// The three ABS podcast shapes share metadata and settings. Only an expanded
// episode includes its track URL, size and duration.
type podcastMedia struct {
	id       string
	metadata Metadata
	fileTags map[string]string
	cover    *string
	count    int
	size     int64
	episodes []podcastEpisode
	match    *models.PodcastShow
}

func newPodcastMedia(li LibraryItem, stats *models.AudiobookFileStats) *podcastMedia {
	var tags map[string]string
	var match *models.PodcastShow
	if stats != nil {
		tags = metaTagsFor(stats.PodcastFileDetails)
		match = stats.PodcastMatch
	}
	return &podcastMedia{id: li.ID, metadata: li.Media.Metadata, cover: li.Media.CoverPath,
		count: li.NumFiles, size: li.Size, episodes: []podcastEpisode{}, fileTags: tags, match: match}
}

func (p *podcastMedia) author() string {
	if p.match != nil && p.metadata.Publisher != nil {
		return *p.metadata.Publisher
	}
	return cmp.Or(p.metadata.AuthorName, p.fileTags["tagAlbumArtist"], p.fileTags["tagArtist"])
}

type podcastMetadata struct {
	Title             string   `json:"title"`
	TitleIgnorePrefix *string  `json:"titleIgnorePrefix,omitempty"`
	Author            *string  `json:"author"`
	Description       *string  `json:"description"`
	ReleaseDate       *string  `json:"releaseDate"`
	Genres            []string `json:"genres"`
	Language          *string  `json:"language"`
	Explicit          bool     `json:"explicit"`
	FeedURL           *string  `json:"feedUrl"`
	ImageURL          *string  `json:"imageUrl"`
	ItunesPageURL     *string  `json:"itunesPageUrl"`
	ItunesID          *string  `json:"itunesId"`
	ItunesArtistID    *string  `json:"itunesArtistId"`
	Type              string   `json:"type"`
}

func (p *podcastMedia) mediaMetadata(expanded bool) podcastMetadata {
	m := p.metadata
	out := podcastMetadata{
		Title: m.Title, Author: optString(p.author()), Description: m.Description,
		ReleaseDate: m.PublishedDate, Genres: m.Genres, Language: m.Language, Explicit: m.Explicit,
		ItunesID: optString(p.fileTags["tagItunesId"]), Type: cmp.Or(p.fileTags["tagPodcastType"], "episodic"),
	}
	if out.Language == nil {
		out.Language = optString(p.fileTags["tagLanguage"])
	}
	if show := p.match; show != nil {
		out.ItunesID = new(strconv.FormatInt(show.ID, 10))
		if show.ArtistID != nil {
			out.ItunesArtistID = new(strconv.FormatInt(*show.ArtistID, 10))
		}
		out.FeedURL, out.ItunesPageURL, out.ImageURL = optString(show.FeedURL), optString(show.PageURL), show.Cover
		out.Explicit = show.Explicit
		if date, err := time.Parse(time.RFC3339, show.ReleaseDate); err == nil &&
			((out.ReleaseDate != nil && *out.ReleaseDate == date.Format(time.DateOnly)) ||
				(out.ReleaseDate == nil && m.PublishedYear != nil && *m.PublishedYear+"-01-01" == date.Format(time.DateOnly))) {
			out.ReleaseDate = &show.ReleaseDate
		}
	}
	if expanded {
		out.TitleIgnorePrefix = &m.TitleIgnorePrefix
	}
	return out
}

func (p *podcastMedia) base(expanded bool) map[string]any {
	return map[string]any{
		"id": p.id, wireKeyMetadata: p.mediaMetadata(expanded), "coverPath": p.cover, wireKeyTags: []string{},
		"autoDownloadEpisodes": false, "autoDownloadSchedule": "0 * * * *", "lastEpisodeCheck": nil,
		"maxEpisodesToKeep": 0, "maxNewEpisodesToDownload": 3,
	}
}

func (p *podcastMedia) summary() map[string]any {
	m := p.base(true)
	m["numEpisodes"], m["size"] = p.count, p.size
	return m
}

func (p *podcastMedia) expanded(id string) map[string]any {
	m := p.summary()
	m["libraryItemId"], m["episodes"] = id, p.episodes
	return m
}

func (p *podcastMedia) old(id string) map[string]any {
	m := p.base(false)
	episodes := make([]podcastEpisodeBase, len(p.episodes))
	for i, ep := range p.episodes {
		episodes[i] = ep.podcastEpisodeBase
	}
	m["libraryItemId"], m["episodes"] = id, episodes
	return m
}

type podcastEpisodeBase struct {
	LibraryItemID string       `json:"libraryItemId"`
	PodcastID     string       `json:"podcastId"`
	ID            string       `json:"id"`
	OldEpisodeID  *string      `json:"oldEpisodeId"`
	Index         *int         `json:"index"`
	Season        *string      `json:"season"`
	Episode       *string      `json:"episode"`
	EpisodeType   *string      `json:"episodeType"`
	Title         string       `json:"title"`
	Subtitle      *string      `json:"subtitle"`
	Description   *string      `json:"description"`
	Enclosure     any          `json:"enclosure"`
	GUID          *string      `json:"guid"`
	PubDate       *string      `json:"pubDate"`
	Chapters      []ChapterABS `json:"chapters"`
	AudioFile     AudioFile    `json:"audioFile"`
	PublishedAt   *int64       `json:"publishedAt"`
	AddedAt       int64        `json:"addedAt"`
	UpdatedAt     int64        `json:"updatedAt"`
}

type podcastEpisode struct {
	podcastEpisodeBase
	AudioTrack AudioTrack `json:"audioTrack"`
	Size       int64      `json:"size"`
	Duration   float64    `json:"duration"`
}

func episodeFromFile(id, root string, f *models.MediaFile) podcastEpisode {
	ep := f.PodcastEpisode
	af := buildAudioFiles(root, []*models.MediaFile{f}, "", "")[0]
	out := podcastEpisode{
		podcastEpisodeBase: podcastEpisodeBase{
			ID: ep.ContentID, PodcastID: id, LibraryItemID: id, Title: ep.Title,
			Description: optString(cmp.Or(ep.Overview, af.MetaTags["tagComment"], af.MetaTags["tagDescription"])),
			Subtitle:    optString(af.MetaTags["tagSubtitle"]), Chapters: af.Chapters, AudioFile: af,
			AddedAt: msOr(ep.CreatedAt, af.AddedAt), UpdatedAt: msOr(ep.UpdatedAt, af.UpdatedAt),
		},
		AudioTrack: AudioTrack{AudioFile: af, Title: af.Metadata.Filename, ContentURL: "/api/items/" + id + "/file/" + af.Ino},
		Size:       af.Metadata.Size, Duration: af.Duration,
	}
	out.Episode = optString(cmp.Or(af.MetaTags["tagTrack"], af.MetaTags["tagSeriesPart"]))
	out.Season = optString(af.MetaTags["tagDisc"])
	switch kind := af.MetaTags["tagEpisodeType"]; kind {
	case "full", "trailer", "bonus":
		out.EpisodeType = &kind
	}
	if ep.AirDate != nil {
		out.PublishedAt = new(ep.AirDate.UnixMilli())
		out.PubDate = new(ep.AirDate.Format(time.RFC1123Z))
	} else if date := af.MetaTags["tagDate"]; date != "" {
		for _, layout := range []string{time.DateOnly, time.RFC3339, time.RFC1123Z, time.RFC1123, "2006-01", "2006"} {
			if t, err := time.Parse(layout, date); err == nil {
				out.PublishedAt, out.PubDate = new(t.UnixMilli()), &date
				break
			}
		}
	}
	return out
}

func setPodcastEpisodes(li *LibraryItem, root string, files []*models.MediaFile) {
	p := li.Media.podcast
	p.size = 0
	for _, f := range files {
		if f == nil || f.PodcastEpisode == nil || f.PodcastEpisode.SeriesID != li.ID {
			continue
		}
		ep := episodeFromFile(li.ID, root, f)
		p.episodes = append(p.episodes, ep)
		af := ep.AudioFile
		li.LibraryFiles = append(li.LibraryFiles, LibraryFile{Ino: af.Ino, Metadata: af.Metadata, FileType: fileTypeAudio, AddedAt: af.AddedAt, UpdatedAt: af.UpdatedAt})
		p.size += ep.Size
	}
	p.count = len(p.episodes)
	li.Size, li.NumFiles, li.IsMissing = p.size, p.count, p.count == 0
}

// A session capability grants one episode's track. Never fall back to the
// show's first file when the selected episode was removed or access changed.
func episodeFiles(files []*models.MediaFile, episodeID string) []*models.MediaFile {
	if episodeID == "" {
		return files
	}
	for i, f := range files {
		if f != nil && f.EpisodeID == episodeID {
			return files[i : i+1]
		}
	}
	return nil
}
