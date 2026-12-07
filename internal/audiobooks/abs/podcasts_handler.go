package abs

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"golang.org/x/net/html"

	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Podcast libraries expose scanned episodes. Creating a subscription or
// downloading episodes into a media folder would write to the user's library.

// validABSURL reports whether raw is a URL as JavaScript's URL constructor
// accepts it (Audiobookshelf's validateUrl): absolute, and with a host for
// web URLs.
func validABSURL(raw any) bool {
	s, ok := raw.(string)
	if !ok || s == "" {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "ws", "wss", "ftp":
		return u.Host != ""
	}
	return true
}

// requireAdminRequest answers 401 without a principal and 403 unless the
// caller is an acting administrator.
func (h *Handler) requireAdminRequest(w http.ResponseWriter, r *http.Request) (ctxAuth, bool) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return ctxAuth{}, false
	}
	return a, h.requireABSWrite(w, r, a)
}

// findLibraryFolder returns, among the caller's libraries, the library with
// ID libraryID and its folder folderID. Either may be missing.
func (h *Handler) findLibraryFolder(w http.ResponseWriter, r *http.Request, a ctxAuth, libraryID, folderID string) (lib *AudiobookLibrary, folder *AudiobookLibraryFolder, ok bool) {
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return nil, nil, false
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs podcast: list libraries failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return nil, nil, false
	}
	for i := range libs {
		if audiobookLibraryID(libs[i]) != libraryID {
			continue
		}
		lib = &libs[i]
		for j := range lib.Folders {
			if strconv.FormatInt(lib.Folders[j].ID, 10) == folderID {
				folder = &lib.Folders[j]
			}
		}
	}
	return lib, folder, true
}

// handleCreatePodcast — POST /api/podcasts.
func (h *Handler) handleCreatePodcast(w http.ResponseWriter, r *http.Request) {
	a, ok := h.requireAdminRequest(w, r)
	if !ok {
		return
	}
	var body struct {
		Media *struct {
			Metadata map[string]any `json:"metadata"`
		} `json:"media"`
		LibraryID any `json:"libraryId"`
		FolderID  any `json:"folderId"`
		Path      any `json:"path"`
	}
	_ = decodeABSBody(r, &body)
	if body.Media == nil || body.Media.Metadata == nil {
		writeABSText(w, http.StatusBadRequest, `Invalid request body. "media" and "media.metadata" are required`)
		return
	}
	libraryID, _ := body.LibraryID.(string)
	folderID, _ := body.FolderID.(string)
	lib, folder, ok := h.findLibraryFolder(w, r, a, libraryID, folderID)
	if !ok {
		return
	}
	if lib == nil {
		writeABSText(w, http.StatusNotFound, "Library not found")
		return
	}
	if folder == nil {
		writeABSText(w, http.StatusNotFound, "Folder not found")
		return
	}
	podcastPath, _ := body.Path.(string)
	if strings.TrimSpace(podcastPath) == "" {
		writeABSText(w, http.StatusBadRequest, `Invalid request body. "path" must be a non-empty string`)
		return
	}
	root := path.Clean(strings.ReplaceAll(folder.Path, `\`, "/"))
	p := path.Clean(strings.ReplaceAll(podcastPath, `\`, "/"))
	if p != root && !strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/") {
		writeABSText(w, http.StatusBadRequest, "Podcast path must be inside the selected library folder")
		return
	}
	writeABSStatus(w, http.StatusForbidden)
}

// handlePodcastFeed — POST /api/podcasts/feed. Silo reads no podcast feeds,
// so a valid URL gets Audiobookshelf's answer for a feed it could not read.
func (h *Handler) handlePodcastFeed(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdminRequest(w, r); !ok {
		return
	}
	var body struct {
		RSSFeed any `json:"rssFeed"`
	}
	_ = decodeABSBody(r, &body)
	if !validABSURL(body.RSSFeed) {
		writeABSText(w, http.StatusBadRequest, `Invalid request body. "rssFeed" must be a valid URL`)
		return
	}
	writeABSText(w, http.StatusNotFound, "Podcast RSS feed request failed or invalid response data")
}

// handleParseOPML — POST /api/podcasts/opml/parse: the RSS feeds an OPML
// document lists, as {feeds: [{title, feedUrl}]}.
func (h *Handler) handleParseOPML(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdminRequest(w, r); !ok {
		return
	}
	var body struct {
		OPMLText any `json:"opmlText"`
	}
	_ = decodeABSBody(r, &body)
	text, ok := body.OPMLText.(string)
	if !ok || text == "" {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"feeds": parseOPMLFeeds(text)})
}

// opmlFeed is one feed parseOPML finds.
type opmlFeed struct {
	Title   string `json:"title"`
	FeedURL string `json:"feedUrl"`
}

// parseOPMLFeeds is Audiobookshelf's parseOPML: every outline tag with
// type="rss" and an xmlUrl, read leniently as htmlparser2 reads it (tag and
// attribute names in any case, malformed markup tolerated).
func parseOPMLFeeds(text string) []opmlFeed {
	feeds := []opmlFeed{}
	z := html.NewTokenizer(strings.NewReader(text))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			if !errors.Is(z.Err(), io.EOF) {
				slog.Debug("abs opml parse stopped", "component", "audiobooks", "err", z.Err())
			}
			return feeds
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			continue
		}
		t := z.Token()
		if t.Data != "outline" {
			continue
		}
		attrs := map[string]string{}
		for _, at := range t.Attr {
			attrs[strings.ToLower(at.Key)] = at.Val
		}
		if attrs["type"] != "rss" || attrs["xmlurl"] == "" {
			continue
		}
		title := attrs["title"]
		if title == "" {
			title = attrs["text"]
		}
		feeds = append(feeds, opmlFeed{Title: title, FeedURL: attrs["xmlurl"]})
	}
}

// handleCreatePodcastsFromOPML — POST /api/podcasts/opml/create.
func (h *Handler) handleCreatePodcastsFromOPML(w http.ResponseWriter, r *http.Request) {
	a, ok := h.requireAdminRequest(w, r)
	if !ok {
		return
	}
	var body struct {
		Feeds     []any `json:"feeds"`
		LibraryID any   `json:"libraryId"`
		FolderID  any   `json:"folderId"`
	}
	_ = decodeABSBody(r, &body)
	valid := len(body.Feeds) > 0
	for _, f := range body.Feeds {
		valid = valid && validABSURL(f)
	}
	if !valid {
		writeABSText(w, http.StatusBadRequest, `Invalid request body. "feeds" must be an array of RSS feed URLs`)
		return
	}
	libraryID, okLib := nonEmptyString(body.LibraryID)
	folderID, okFolder := nonEmptyString(body.FolderID)
	if !okLib || !okFolder {
		writeABSText(w, http.StatusBadRequest, `Invalid request body. "libraryId" and "folderId" are required`)
		return
	}
	_, folder, ok := h.findLibraryFolder(w, r, a, libraryID, folderID)
	if !ok {
		return
	}
	if folder == nil {
		writeABSText(w, http.StatusNotFound, "Folder not found")
		return
	}
	writeABSStatus(w, http.StatusForbidden)
}

// handlePodcastItemRoute matches PodcastController's read routes. The
// server-side feed queue is distinct from downloading existing media to a phone.
func (h *Handler) handlePodcastItemRoute(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	item, err := h.libraryItemByID(r.Context(), chi.URLParam(r, "id"), access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs podcast route: item lookup failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if item == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if item.Type != models.MediaTypePodcast {
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if r.Method != http.MethodGet {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	if id := chi.URLParam(r, "episodeId"); id != "" {
		files, err := h.deps.MediaStore.GetMediaFiles(r.Context(), item.ContentID, access)
		if err != nil {
			absError(w, r, http.StatusInternalServerError, "load episode", err)
			return
		}
		selected := episodeFiles(files, id)
		if len(selected) == 0 {
			writeABSStatus(w, http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, episodeFromFile(item.ContentID, itemRootPath(files), selected[0]).podcastEpisodeBase)
		return
	}
	switch path.Base(r.URL.Path) {
	case podcastDownloads:
		writeJSON(w, http.StatusOK, map[string]any{podcastDownloads: []any{}})
	case "search-episode":
		writeABSText(w, http.StatusBadRequest, "Podcast does not have an RSS feed URL")
	case "checknew":
		if h.requireABSWrite(w, r, a) {
			writeABSText(w, http.StatusBadRequest, "Podcast has no rss feed url")
		}
	default:
		writeABSStatus(w, http.StatusForbidden)
	}
}

// PodcastDirectory searches the remote directory; MediaStore.SearchPodcasts
// searches the viewer's scanned library. Neither follows a feed URL.
type PodcastDirectory interface {
	PodcastDirectoryEnabled(context.Context) (bool, error)
	SearchPodcastDirectory(ctx context.Context, folderID int, term, country string) ([]models.PodcastShow, error)
}

func (h *Handler) directoryShows(w http.ResponseWriter, r *http.Request, term, country string) ([]models.PodcastShow, bool) {
	if h.deps.PodcastDirectory == nil {
		return nil, true
	}
	a, ok := absAuthFrom(r)
	if !ok {
		writeABSStatus(w, http.StatusUnauthorized)
		return nil, false
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return nil, false
	}
	shows, err := h.deps.PodcastDirectory.SearchPodcastDirectory(r.Context(), 0, term, country)
	if err != nil {
		slog.WarnContext(r.Context(), "abs podcast directory search failed", "error", logredact.SanitizeURLError(err))
		return nil, true
	}
	if access.Active() {
		shows = slices.DeleteFunc(shows, func(show models.PodcastShow) bool { return show.Explicit })
	}
	return shows, true
}

// handleSearchPodcast — GET /api/search/podcast.
func (h *Handler) handleSearchPodcast(w http.ResponseWriter, r *http.Request) {
	term, ok := queryParamString(w, r, "term", true)
	if !ok {
		return
	}
	country, ok := queryParamString(w, r, "country", false)
	if !ok {
		return
	}
	if term == "" {
		writeJSON(w, http.StatusOK, nil)
		return
	}
	shows, ok := h.directoryShows(w, r, term, cmp.Or(country, "us"))
	if !ok {
		return
	}
	type hit struct {
		models.PodcastShow
		Description string `json:"description"`
	}
	out := make([]hit, 0, len(shows))
	for _, show := range shows {
		description := descriptionText.Replace(show.DescriptionPlain)
		if show.DescriptionHTML != "" {
			description = sanitizeDescription(show.DescriptionHTML)
			show.DescriptionPlain = stripAllTags(show.DescriptionHTML)
		}
		out = append(out, hit{show, description})
	}
	writeJSON(w, http.StatusOK, out)
}
