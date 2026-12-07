package audiobooks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// Two profiles on one account. Both can listen to podcasts; only the first
// can read the ebook. Requests use the mounted router and production stores.
type absReaderFixture struct {
	*progressFixture
	router           http.Handler
	handler          *abs.Handler
	reader           *handlers.EbookReaderHandler
	ebooks, podcasts int
	ebook, show      string
}

func (f *absReaderFixture) AuthenticateAPIKey(_ context.Context, key string) (abs.Principal, error) {
	switch key {
	case "sa_reader":
		return abs.Principal{UserID: f.uid, ProfileID: f.profile}, nil
	case "sa_other":
		return abs.Principal{UserID: f.uid, ProfileID: "other"}, nil
	}
	return abs.Principal{}, abs.ErrAPIKeyRefused
}

func (f *absReaderFixture) ResolveABSAccess(_ context.Context, _ string, profile string) (catalog.AccessFilter, error) {
	filter := catalog.AccessFilter{UserID: f.account, ProfileID: profile, AllowedLibraryIDs: []int{f.podcasts}}
	if profile == f.profile {
		filter.AllowedLibraryIDs = append(filter.AllowedLibraryIDs, f.ebooks)
	} else {
		filter.MaxAdvisoryAge = 12
	}
	return filter, nil
}

func (f *absReaderFixture) ResolveABSOwnerAccess(ctx context.Context, uid, profile string) (catalog.AccessFilter, bool, error) {
	access, err := f.ResolveABSAccess(ctx, uid, profile)
	return access, false, err
}

func newABSReaderFixture(t *testing.T) *absReaderFixture {
	t.Helper()
	f := &absReaderFixture{progressFixture: newProgressFixture(t)}
	ctx := t.Context()
	root := t.TempDir()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	library := func(kind, title string) (int, string) {
		t.Helper()
		var folder int
		if err := f.pool.QueryRow(ctx, `INSERT INTO media_folders(type, name) VALUES($1,$2) RETURNING id`,
			kind+"s", f.unique+"-"+kind).Scan(&folder); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := f.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folder); err != nil {
				t.Error(err)
			}
		})
		id := f.unique + "-" + kind
		exec(`INSERT INTO media_folder_paths(media_folder_id,path) VALUES($1,$2)`, folder, filepath.Join(root, kind))
		exec(`INSERT INTO media_items(content_id,type,title) VALUES($1,$2,$3)`, id, kind, title)
		exec(`INSERT INTO media_item_libraries(content_id,media_folder_id,first_seen_at) VALUES($1,$2,now())`, id, folder)
		return folder, id
	}
	file := func(kind, contentID, episodeID string, folder int, filename string, duration int) {
		t.Helper()
		dir := filepath.Join(root, kind, contentID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, filename)
		if err := os.WriteFile(path, []byte(filename), 0o600); err != nil {
			t.Fatal(err)
		}
		observedRoot := dir
		if kind == "ebook" {
			observedRoot = path
		}
		exec(`INSERT INTO media_files(content_id,episode_id,media_folder_id,base_type,file_path,observed_root_path,file_size,duration)
		      VALUES ($1,NULLIF($2,''),$3,$4,$5,$6,$7,$8)`, contentID, episodeID, folder, kind, path, observedRoot, len(filename), duration)
	}
	f.ebooks, f.ebook = library("ebook", "Passages")
	file("ebook", f.ebook, "", f.ebooks, "Passages.pdf", 0)
	file("ebook", f.ebook, "", f.ebooks, "Passages.epub", 0)
	exec(`UPDATE media_files SET presentation_group_key=file_path WHERE content_id=$1`, f.ebook)
	f.podcasts, f.show = library("podcast", "Field Notes")
	for i, title := range []string{"Arrival", "Departure"} {
		id := f.show + "-" + title
		exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,1,$3,$4)`,
			id, f.show, i+1, title)
		file("podcast", f.show, id, f.podcasts, title+".mp3", 300*(i+1))
	}
	exec(`UPDATE media_files SET audio_details = '{"tags":{"artist":"Ada Lab"}}' WHERE content_id = $1`, f.show)
	file("podcast", f.show, f.show+"-Arrival", f.podcasts, "alternate.mp3", 1200)
	items, files := catalog.NewItemRepository(f.pool), scanner.NewFileRepository(f.pool)
	f.reader = handlers.NewEbookReaderHandler(&handlers.MediaFileAuthorizer{FileResolver: files, ItemAccess: items})
	f.reader.ProgressStore = handlers.NewPGEbookReaderProgressStore(f.pool)
	h := abs.New(abs.Dependencies{
		APIKeys: f, AccessResolver: f, EbookReader: f.reader, ProgressStore: f.store,
		MediaStore: &ABSMediaStore{Items: items, Files: files, Pool: f.pool}, PlaybackSessionStore: &ABSPlaybackSessionStore{Pool: f.pool},
	})
	t.Cleanup(h.Close)
	router := chi.NewRouter()
	h.Mount(router)
	f.router = router
	f.handler = h
	return f
}

func (f *absReaderFixture) request(t *testing.T, key, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	if rec.Code != status {
		t.Fatalf("%s %s: got %d %q, want %d", method, path, rec.Code, rec.Body.String(), status)
	}
	return rec
}

func (f *absReaderFixture) get(t *testing.T, path string, out any) {
	t.Helper()
	rec := f.request(t, "sa_reader", http.MethodGet, path, "", http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		t.Fatalf("%s: %v: %s", path, err, rec.Body)
	}
}

type absShelfEntity struct {
	ID            string
	Size          int64
	RecentEpisode struct{ ID string }
	Media         struct {
		NumEpisodes int
		Size        int64
	}
}

func (f *absReaderFixture) shelf(t *testing.T, library int, id string) []absShelfEntity {
	t.Helper()
	var shelves []struct {
		ID       string
		Entities []absShelfEntity
	}
	f.get(t, "/api/libraries/"+strconv.Itoa(library)+"/personalized", &shelves)
	for _, s := range shelves {
		if s.ID == id {
			return s.Entities
		}
	}
	return nil
}

func TestABSReaderScanEventsDB(t *testing.T) {
	f := newABSReaderFixture(t)
	ctx := t.Context()
	reader, err := f.handler.AuthenticateSocket(ctx, "sa_reader")
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.handler.AuthenticateSocket(ctx, "sa_other")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-time.Hour)
	for id, folder := range map[string]int{f.ebook: f.ebooks, f.show: f.podcasts} {
		added := abs.SocketMessage{Event: abs.SocketItemsAdded, Since: &start, Limit: 10,
			To: abs.SocketAudience{Kind: abs.SocketToLibrary, LibraryID: strconv.Itoa(folder)}}
		updated := abs.SocketMessage{Event: abs.SocketItemUpdated, ContentIDs: []string{id}}
		payload, ok := f.handler.SocketPayload(ctx, reader, added)
		items, list := payload.([]abs.LibraryItem)
		if !ok || !list || len(items) != 1 || items[0].ID != id || len(items[0].LibraryFiles) != 2 {
			t.Fatalf("scan notification for %s: %+v", id, payload)
		}
		payload, ok = f.handler.SocketPayload(ctx, reader, updated)
		item, detail := payload.(abs.LibraryItem)
		if !ok || !detail || item.ID != id || len(item.LibraryFiles) != 2 {
			t.Fatalf("metadata notification for %s: %+v", id, payload)
		}
		for _, event := range []abs.SocketMessage{added, updated} {
			if _, visible := f.handler.SocketPayload(ctx, other, event); visible != (folder == f.podcasts) {
				t.Fatalf("second profile: %s for %s visible=%t", event.Event, id, visible)
			}
		}
	}
}

func TestABSEbookFilesDB(t *testing.T) {
	f := newABSReaderFixture(t)
	item := "/api/items/" + f.ebook
	var detail struct {
		MediaType    string
		RelPath      string
		IsFile       bool
		LibraryFiles []abs.LibraryFile
		Media        struct {
			EbookFile abs.EbookFile
			Tracks    []abs.AudioTrack
		}
	}
	f.get(t, item+"?expanded=1", &detail)
	if detail.MediaType != "book" || detail.RelPath != f.ebook || detail.IsFile || detail.Media.Tracks == nil || len(detail.Media.Tracks) != 0 ||
		detail.Media.EbookFile.EbookFormat != "epub" || detail.Media.EbookFile.Ino == "" ||
		detail.Media.EbookFile.FileType != "ebook" || detail.Media.EbookFile.IsSupplementary != nil {
		t.Fatalf("ebook detail: %+v", detail)
	}
	var browse struct{ Results []abs.MinifiedLibraryItem }
	f.get(t, "/api/libraries/"+strconv.Itoa(f.ebooks)+"/items?limit=10", &browse)
	if len(browse.Results) != 1 || browse.Results[0].RelPath != detail.RelPath || browse.Results[0].IsFile ||
		browse.Results[0].NumFiles != 2 || browse.Results[0].Size != int64(len("Passages.pdf")+len("Passages.epub")) ||
		browse.Results[0].Media.EbookFormat == nil || *browse.Results[0].Media.EbookFormat != "epub" {
		t.Fatalf("ebook browse omitted an edition: %+v", browse.Results)
	}
	bytes := item + "/ebook"
	for _, url := range []string{bytes, "/abs" + bytes + "/" + detail.Media.EbookFile.Ino} {
		resp := f.request(t, "sa_reader", http.MethodGet, url, "", http.StatusOK)
		if resp.Body.String() != "Passages.epub" || resp.Header().Get("Content-Type") != "application/epub+zip" {
			t.Fatalf("%s: %s %q", url, resp.Header(), resp.Body)
		}
		head := f.request(t, "sa_reader", http.MethodHead, url, "", http.StatusOK)
		if head.Body.Len() != 0 || head.Header().Get("Content-Length") != strconv.Itoa(len("Passages.epub")) {
			t.Fatalf("HEAD %s: %s %q", url, head.Header(), head.Body)
		}
		f.request(t, "", http.MethodGet, url, "", http.StatusUnauthorized)
		f.request(t, "sa_other", http.MethodGet, url, "", http.StatusNotFound)
	}
	var pdfIno string
	for _, file := range detail.LibraryFiles {
		if file.Metadata.Filename == "Passages.pdf" {
			pdfIno = file.Ino
		}
	}
	if pdfIno == "" {
		t.Fatal("ebook detail omitted the PDF edition")
	}
	pdfURL := bytes + "/" + pdfIno
	if pdf := f.request(t, "sa_reader", http.MethodGet, pdfURL, "", http.StatusOK); pdf.Body.String() != "Passages.pdf" || pdf.Header().Get("Content-Type") != "application/pdf" {
		t.Fatalf("PDF edition: %s %q", pdf.Header(), pdf.Body)
	}
	f.request(t, "sa_other", http.MethodGet, pdfURL, "", http.StatusNotFound)
	req := httptest.NewRequest(http.MethodGet, bytes+"/"+detail.Media.EbookFile.Ino, nil)
	req.Header.Set("Authorization", "Bearer sa_reader")
	req.Header.Set("Range", "bytes=0-3")
	part := httptest.NewRecorder()
	f.router.ServeHTTP(part, req)
	if part.Code != http.StatusPartialContent || part.Body.String() != "Pass" || part.Header().Get("Content-Range") != "bytes 0-3/13" {
		t.Fatalf("ebook range: %d %v %q", part.Code, part.Header(), part.Body)
	}
}

func TestABSEbookReaderRoutesDB(t *testing.T) {
	f := newABSReaderFixture(t)
	progress := "/api/me/progress/" + f.ebook
	turn := `{"ebookLocation":"epubcfi(/6/4!/4/2:8)","ebookProgress":0.4,"lastUpdate":` +
		strconv.FormatInt(time.Now().Add(-time.Hour).UnixMilli(), 10) + `}`
	f.request(t, "sa_reader", http.MethodPatch, progress, turn, http.StatusOK)
	access, _ := f.ResolveABSAccess(t.Context(), f.uid, f.profile)
	native, err := f.reader.ReaderProgress(t.Context(), f.account, f.profile, f.ebook, access)
	if err != nil || native == nil || native.Location != "epubcfi(/6/4!/4/2:8)" || native.Progress != 0.4 {
		t.Fatalf("native resume: %+v, %v", native, err)
	}
	var startup struct{ MediaProgress []map[string]any }
	f.get(t, "/api/me/progress", &startup)
	if len(startup.MediaProgress) != 1 || startup.MediaProgress[0]["ebookLocation"] != native.Location ||
		startup.MediaProgress[0]["ebookProgress"] != 0.4 || startup.MediaProgress[0]["libraryItemId"] != f.ebook {
		t.Fatalf("startup progress: %+v", startup)
	}
	if shelf := f.shelf(t, f.ebooks, "continue-reading"); len(shelf) != 1 || shelf[0].ID != f.ebook {
		t.Fatalf("Continue Reading: %+v", shelf)
	}
	id := abs.ProgressID(f.uid, f.profile, f.ebook)
	f.request(t, "sa_reader", http.MethodGet, "/api/me/progress/"+id+"/remove-from-continue-listening", "", http.StatusOK)
	if shelf := f.shelf(t, f.ebooks, "continue-reading"); len(shelf) != 0 {
		t.Fatalf("hidden ebook on Continue Reading: %+v", shelf)
	}
	f.request(t, "sa_reader", http.MethodPatch, "/api/me/progress/batch/update",
		fmt.Sprintf(`[{"libraryItemId":%q,"isFinished":true}]`, f.ebook), http.StatusOK)
	if shelf := f.shelf(t, f.ebooks, "read-again"); len(shelf) != 1 || shelf[0].ID != f.ebook {
		t.Fatalf("Read Again: %+v", shelf)
	}
	f.request(t, "sa_other", http.MethodPatch, progress, turn, http.StatusNotFound)
	f.request(t, "sa_reader", http.MethodDelete, "/api/me/progress/"+id, "", http.StatusOK)
	f.request(t, "sa_reader", http.MethodPatch, progress, turn, http.StatusOK)
	f.request(t, "sa_reader", http.MethodGet, progress, "", http.StatusNotFound)
}

const podcastFixtureSize = int64(len("Arrival.mp3") + len("Departure.mp3"))

func TestABSPodcastLibraryStatsDB(t *testing.T) {
	f := newABSReaderFixture(t)
	library := "/api/libraries/" + strconv.Itoa(f.podcasts)
	if _, err := f.pool.Exec(t.Context(), `UPDATE media_items SET genres=ARRAY['Art','Science'] WHERE content_id=$1`, f.show); err != nil {
		t.Fatal(err)
	}
	var picker struct {
		Libraries []struct {
			MediaType string
			Stats     abs.LibraryTotals
			Settings  map[string]json.RawMessage
		}
	}
	f.get(t, "/api/libraries?include=stats", &picker)
	wantTotals := abs.LibraryTotals{TotalItems: 1, NumAudioFiles: 2, TotalDuration: 900, TotalSize: podcastFixtureSize}
	var totals abs.LibraryTotals
	for _, lib := range picker.Libraries {
		if lib.MediaType == "podcast" {
			totals = lib.Stats
			if string(lib.Settings["podcastSearchRegion"]) != `"us"` || lib.Settings["audiobooksOnly"] != nil {
				t.Fatalf("podcast library settings: %s", lib.Settings)
			}
		}
	}
	if totals != wantTotals {
		t.Fatalf("podcast totals: got %+v, want %+v", totals, wantTotals)
	}
	var stats struct {
		abs.LibraryStats
		TotalAuthors     json.RawMessage `json:"totalAuthors"`
		AuthorsWithCount json.RawMessage `json:"authorsWithCount"`
	}
	f.get(t, library+"/stats", &stats)
	if !slices.Equal(stats.GenresWithCount, []abs.StatsGenre{{Genre: "Science", Count: 1}, {Genre: "Art", Count: 1}}) {
		t.Fatalf("genres with equal counts: %+v", stats.GenresWithCount)
	}
	var search struct{ Genres []struct{ Name string } }
	f.get(t, library+"/search?q=%25", &search)
	if len(search.Genres) != 2 || search.Genres[0].Name != "Science" || search.Genres[1].Name != "Art" {
		t.Fatalf("genre search with equal counts: %+v", search.Genres)
	}
	if stats.TotalItems != 1 || stats.NumAudioTracks != 2 || stats.TotalDuration != 900 || stats.TotalSize != totals.TotalSize ||
		len(stats.LongestItems) != 1 || stats.LongestItems[0] != (abs.StatsItemLength{ID: f.show, Title: "Field Notes", Duration: 900}) ||
		len(stats.LargestItems) != 1 || stats.LargestItems[0] != (abs.StatsItemSize{ID: f.show, Title: "Field Notes", Size: totals.TotalSize}) ||
		stats.TotalAuthors != nil || stats.AuthorsWithCount != nil {
		t.Fatalf("podcast statistics: %+v", stats)
	}
}

func TestABSPodcastSearchDB(t *testing.T) {
	f := newABSReaderFixture(t)
	library := "/api/libraries/" + strconv.Itoa(f.podcasts)
	var search struct {
		Podcast []struct {
			LibraryItem struct {
				ID           string
				LibraryFiles []abs.LibraryFile
				Media        struct {
					Metadata    struct{ Author string }
					NumEpisodes int
					Episodes    []json.RawMessage
				}
			}
		}
		Episodes []struct {
			LibraryItem struct {
				ID            string
				RecentEpisode struct{ ID string }
			}
		}
	}
	f.get(t, library+"/search?q=Departure", &search)
	if len(search.Episodes) != 1 || search.Episodes[0].LibraryItem.ID != f.show || search.Episodes[0].LibraryItem.RecentEpisode.ID != f.show+"-Departure" {
		t.Fatalf("episode search: %+v", search)
	}
	f.get(t, library+"/search?q=Ada", &search)
	if len(search.Podcast) != 1 || len(search.Episodes) != 0 {
		t.Fatalf("podcast author search: %+v", search)
	}
	hit := search.Podcast[0].LibraryItem
	if hit.ID != f.show || hit.Media.Metadata.Author != "Ada Lab" || len(hit.LibraryFiles) != 2 ||
		hit.Media.NumEpisodes != 0 || hit.Media.Episodes == nil || len(hit.Media.Episodes) != 0 {
		t.Fatalf("podcast search hit: %+v", hit)
	}
	for _, q := range []string{"%20", "%25", "a"} {
		f.get(t, library+"/search?q="+q, &search)
		if len(search.Podcast) != 1 || len(search.Episodes) != 2 || search.Episodes[0].LibraryItem.RecentEpisode.ID != f.show+"-Arrival" {
			t.Fatalf("show and episodes for %q: %+v", q, search)
		}
	}
}

func TestABSPodcastOfflineResumeDB(t *testing.T) {
	f := newABSReaderFixture(t)
	library := "/api/libraries/" + strconv.Itoa(f.podcasts)
	first, second := f.show+"-Arrival", f.show+"-Departure"
	old := time.Now().Add(-time.Hour).UnixMilli()
	upload := fmt.Sprintf(`{"sessions":[
		{"id":%q,"libraryItemId":%q,"episodeId":%q,"currentTime":37,"timeListening":4,"updatedAt":%d},
		{"id":%q,"libraryItemId":%q,"episodeId":%q,"displayTitle":"Departure","displayAuthor":"On the phone","currentTime":83,"timeListening":8,"updatedAt":%d}]}`,
		f.unique+"-s1", f.show, first, old, f.unique+"-s2", f.show, second, old+1)
	for range 2 {
		f.request(t, "sa_reader", http.MethodPost, "/api/session/local-all", upload, http.StatusOK)
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE media_items SET title='Renamed show', poster_path='cover.jpg' WHERE content_id=$1`, f.show); err != nil {
		t.Fatal(err)
	}
	progress := "/api/me/progress/" + f.show + "/"
	for ep, want := range map[string]float64{first: 37, second: 83} {
		var p map[string]any
		f.get(t, progress+ep, &p)
		if p["currentTime"] != want || p["episodeId"] != ep || p["libraryItemId"] != f.show || p["mediaItemType"] != "podcastEpisode" {
			t.Fatalf("offline progress for %s: %+v", ep, p)
		}
		f.request(t, "sa_other", http.MethodGet, progress+ep, "", http.StatusNotFound)
		var history struct {
			Total    int
			Sessions []struct {
				EpisodeID, DisplayTitle, DisplayAuthor string
				CoverPath                              *string
			}
		}
		f.get(t, "/api/me/item/listening-sessions/"+f.show+"/"+ep, &history)
		title, author := "Field Notes", "Ada Lab"
		if ep == second {
			title, author = "Departure", "On the phone"
		}
		if history.Total != 1 || len(history.Sessions) != 1 || history.Sessions[0].EpisodeID != ep ||
			history.Sessions[0].DisplayTitle != title || history.Sessions[0].DisplayAuthor != author || history.Sessions[0].CoverPath != nil {
			t.Fatalf("episode history after duplicate upload: %+v", history)
		}
	}
	f.checkPodcastShelves(t, second)
	f.request(t, "sa_reader", http.MethodPatch, progress+second, `{"isFinished":true}`, http.StatusOK)
	var recent struct {
		Episodes    []struct{ ID string }
		Limit, Page int
	}
	f.get(t, library+"/recent-episodes", &recent)
	if recent.Episodes == nil || len(recent.Episodes) != 0 || recent.Limit != 0 || recent.Page != 0 {
		t.Fatalf("recent episodes without limit: %+v", recent)
	}
	f.get(t, library+"/recent-episodes?limit=1", &recent)
	if len(recent.Episodes) != 1 || recent.Episodes[0].ID != first {
		t.Fatalf("recent unfinished episodes: %+v", recent)
	}
	f.request(t, "sa_reader", http.MethodDelete, "/api/me/progress/"+abs.ProgressID(f.uid, f.profile, first), "", http.StatusOK)
	f.request(t, "sa_reader", http.MethodPost, "/api/session/local-all", upload, http.StatusOK)
	f.request(t, "sa_reader", http.MethodGet, progress+first, "", http.StatusNotFound)
	var p map[string]any
	f.get(t, progress+second, &p)
	if p["isFinished"] != true {
		t.Fatalf("replayed upload reopened finished episode: %+v", p)
	}
}

func TestABSMatchedPodcastDB(t *testing.T) {
	f := newABSReaderFixture(t)
	ctx := t.Context()
	item := "/api/items/" + f.show
	library := "/api/libraries/" + strconv.Itoa(f.podcasts)
	episode := f.show + "-Departure"
	progress := "/api/me/progress/" + f.show + "/"
	f.request(t, "sa_reader", http.MethodPatch, progress+episode, `{"currentTime":47}`, http.StatusOK)
	f.request(t, "sa_reader", http.MethodPatch, progress+f.show+"-Arrival", `{"currentTime":18}`, http.StatusOK)
	f.request(t, "sa_other", http.MethodGet, item, "", http.StatusOK)
	if _, err := f.pool.Exec(ctx, `WITH saved AS (
		INSERT INTO podcast_show_matches(content_id,itunes_id,details) VALUES ($1,42,
		  '{"artistId":8,"feedUrl":"https://example.org/feed","cover":"https://example.org/show.jpg","explicit":true}')
		RETURNING content_id)
		UPDATE media_items SET title='Selected show', studios=ARRAY['New publisher'], overview='Saved description'
		FROM saved WHERE media_items.content_id=saved.content_id`, f.show); err != nil {
		t.Fatal(err)
	}
	type showItem struct {
		ID        string
		IsMissing bool
		Media     struct {
			Metadata struct {
				Title, Author, Description, ItunesID, ItunesArtistID, FeedURL, ImageURL string
				Explicit                                                                bool
			}
			NumEpisodes int
		}
	}
	check := func(item showItem) {
		t.Helper()
		m := item.Media.Metadata
		if item.ID != f.show || m.Title != "Selected show" || m.Author != "New publisher" || m.Description != "Saved description" ||
			m.ItunesID != "42" || m.ItunesArtistID != "8" || m.FeedURL != "https://example.org/feed" ||
			m.ImageURL != "https://example.org/show.jpg" || !m.Explicit {
			t.Fatalf("saved show metadata: %+v", item)
		}
	}
	var browse struct{ Results []showItem }
	f.get(t, library+"/items?minified=1", &browse)
	if len(browse.Results) != 1 {
		t.Fatalf("browse: %+v", browse)
	}
	check(browse.Results[0])
	var search struct {
		Podcast []struct{ LibraryItem showItem }
	}
	for _, q := range []string{"Selected", "publisher", "42"} {
		f.get(t, library+"/search?q="+q, &search)
		if len(search.Podcast) != 1 {
			t.Fatalf("search %q: %+v", q, search)
		}
		check(search.Podcast[0].LibraryItem)
	}
	var detail showItem
	f.get(t, item+"?expanded=1", &detail)
	check(detail)
	if detail.Media.NumEpisodes != 2 {
		t.Fatalf("matched show lost local episodes: %+v", detail)
	}
	var play struct {
		LibraryItemID, EpisodeID, DisplayAuthor, DisplayTitle string
		AudioTracks                                           []abs.AudioTrack
		StartTime                                             float64
	}
	rec := f.request(t, "sa_reader", http.MethodPost, item+"/play/"+episode, `{"forceDirectPlay":true}`, http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &play); err != nil {
		t.Fatal(err)
	}
	if play.LibraryItemID != f.show || play.EpisodeID != episode || play.DisplayTitle != "Departure" ||
		play.DisplayAuthor != "New publisher" || play.StartTime != 47 || len(play.AudioTracks) != 1 {
		t.Fatalf("play after matching: %+v", play)
	}
	track := play.AudioTracks[0].ContentURL
	if got := f.request(t, "sa_reader", http.MethodGet, track, "", http.StatusOK).Body.String(); got != "Departure.mp3" {
		t.Fatalf("episode bytes = %q", got)
	}
	var arrival struct{ CurrentTime float64 }
	f.get(t, progress+f.show+"-Arrival", &arrival)
	if arrival.CurrentTime != 18 {
		t.Fatalf("other episode resumed at %v", arrival.CurrentTime)
	}
	for _, path := range []string{item, track, track + "/download"} {
		f.request(t, "sa_other", http.MethodGet, path, "", http.StatusNotFound)
	}
	f.request(t, "sa_other", http.MethodPost, item+"/play/"+episode, `{}`, http.StatusNotFound)
	rec = f.request(t, "sa_other", http.MethodGet, library+"/search?q=publisher", "", http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &search); err != nil || len(search.Podcast) != 0 {
		t.Fatalf("restricted search: %s (%v)", rec.Body, err)
	}
	// A show can outlive its last accessible track during the missing-file grace period.
	if _, err := f.pool.Exec(ctx, `UPDATE media_files SET missing_since=now() WHERE content_id=$1`, f.show); err != nil {
		t.Fatal(err)
	}
	detail = showItem{}
	f.get(t, item+"?expanded=1", &detail)
	check(detail)
	if !detail.IsMissing || detail.Media.NumEpisodes != 0 {
		t.Fatalf("matched show without files: %+v", detail)
	}
}

func (f *absReaderFixture) checkPodcastShelves(t *testing.T, newest string) {
	t.Helper()
	if shelf := f.shelf(t, f.podcasts, "continue-listening"); len(shelf) != 2 || shelf[0].RecentEpisode.ID != newest ||
		shelf[0].Size != podcastFixtureSize || shelf[0].Media.NumEpisodes != 0 || shelf[0].Media.Size != 0 {
		t.Fatalf("Continue Listening: %+v", shelf)
	}
	if shelf := f.shelf(t, f.podcasts, "recently-added"); len(shelf) != 1 || shelf[0].Media.NumEpisodes != 0 || shelf[0].Media.Size != podcastFixtureSize {
		t.Fatalf("Recently Added: %+v", shelf)
	}
	// A real scan inserts both episodes in one transaction, with the same created_at.
	if _, err := f.pool.Exec(t.Context(), `UPDATE episodes SET created_at=now() WHERE series_id=$1`, f.show); err != nil {
		t.Fatal(err)
	}
	if shelf := f.shelf(t, f.podcasts, "newest-episodes"); len(shelf) != 2 || shelf[0].RecentEpisode.ID != newest {
		t.Fatalf("Newest Episodes: %+v", shelf)
	}
}
