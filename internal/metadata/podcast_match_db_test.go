package metadata

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
)

type testPodcastProvider struct {
	search func(SearchQuery) ([]SearchResult, error)
	lookup func(MetadataRequest) (*MetadataResult, error)
}

func (testPodcastProvider) Slug() string       { return PodcastProviderID }
func (testPodcastProvider) Name() string       { return "iTunes" }
func (testPodcastProvider) ForTypes() []string { return []string{"podcast"} }
func (p testPodcastProvider) Search(_ context.Context, q SearchQuery) ([]SearchResult, error) {
	return p.search(q)
}
func (p testPodcastProvider) GetMetadata(_ context.Context, r MetadataRequest) (*MetadataResult, error) {
	return p.lookup(r)
}

func TestPodcastProviderCanBeDisabledDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	folder := insertTestFolder(t, pool, "podcasts")
	installation := insertTestInstallation(t, pool, "plugin", true)
	insertTestCapability(t, pool, installation, PodcastProviderID, `{"display_name":"iTunes","default_priority":{"podcast":1}}`)
	repo := NewChainRepository(pool)
	for _, enabled := range []bool{true, false} {
		entry := ChainEntry{PluginInstallationID: installation, CapabilityID: PodcastProviderID, ContentLevel: "podcast", Enabled: enabled}
		if err := repo.SetChain(t.Context(), folder, []ChainEntry{entry}); err != nil {
			t.Fatal(err)
		}
		p, err := itunesPodcastProvider(ResolveChainWithChecker(t.Context(), folder, "podcast", repo, stubMetadataResolver{}, nil))
		if err != nil || (p != nil) != enabled {
			t.Fatalf("enabled=%t: provider=%v error=%v", enabled, p, err)
		}
	}
}

func TestPodcastShowMatchingDB(t *testing.T) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	folder := insertTestFolder(t, pool, "podcasts")
	f := newIdentifyLockFixture(pool)
	root := t.TempDir()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	seed := func(dir string) string {
		t.Helper()
		id := fmt.Sprintf("podcast-test-%d-%s", folder, dir)
		exec(`INSERT INTO media_items(content_id,type,title) VALUES ($1,'podcast','Local title')`, id)
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, id)
		})
		exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES ($1,$2)`, id, folder)
		exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,0,1,'Pilot')`, id+"-pilot", id)
		exec(`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,base_type,base_title)
			VALUES ($1,$2,$3,$4,'podcast','Field Notes')`, id, id+"-pilot", folder, filepath.Join(root, dir, "Pilot.mp3"))
		return id
	}
	a, b := seed("A"), seed("B")
	first := &models.PodcastShow{ID: 31, PodcastShowDetails: models.PodcastShowDetails{
		Title: "Directory title", ArtistName: "First publisher", Genres: []string{"Science"}, Cover: new("https://example.org/first.jpg"),
	}}
	second := &models.PodcastShow{ID: 12, PodcastShowDetails: models.PodcastShowDetails{
		Title: "Directory title", ArtistName: "Second publisher", Genres: []string{"News"},
	}}
	results := []SearchResult{{Podcast: first}, {Podcast: second}}
	p := &testPodcastProvider{}
	chain := []Provider{p}
	f.service.chainCache[chainCacheKeyForTest(folder, "podcast")] = chainCacheEntry{providers: chain, expiresAt: time.Now().Add(time.Hour)}
	lookupID := func(req MetadataRequest) (*MetadataResult, error) {
		if req.ContentType != "podcast" || len(req.ProviderIDs) != 1 || req.ProviderIDs[PodcastProviderID] != "12" {
			t.Fatalf("unexpected collection lookup: %+v", req)
		}
		return &MetadataResult{Podcast: second}, nil
	}
	p.lookup = lookupID
	selectSecond := func(ctx context.Context, id string) error {
		res, err := f.service.ProcessWithProviders(ctx, ProcessRequest{Mode: ModeIdentify, ContentID: id,
			FolderID: strconv.Itoa(folder), ProviderIDs: map[string]string{PodcastProviderID: "12"}}, chain)
		if err == nil && (res == nil || !res.Updated || res.ContentID != id) {
			t.Fatalf("selection changed local identity: %+v", res)
		}
		return err
	}
	scan := func(scope string, want int) {
		t.Helper()
		n, err := f.service.MatchPodcastShows(ctx, folder, scope)
		if err != nil || n != want {
			t.Fatalf("post-scan matches = %d, %v; want %d", n, err, want)
		}
	}
	check := func(id, title, publisher string, collection int64) {
		t.Helper()
		var gotTitle, gotPublisher, episode string
		var gotID int64
		if err := pool.QueryRow(ctx, `SELECT mi.title, COALESCE(mi.studios[1],''), COALESCE(pm.itunes_id,0), f.episode_id
			FROM media_items mi JOIN media_files f USING(content_id) LEFT JOIN podcast_show_matches pm USING(content_id)
			WHERE mi.content_id=$1`, id).Scan(&gotTitle, &gotPublisher, &gotID, &episode); err != nil {
			t.Fatal(err)
		}
		if gotTitle != title || gotPublisher != publisher || gotID != collection || episode != id+"-pilot" {
			t.Fatalf("%s: title=%q publisher=%q collection=%d episode=%q", id, gotTitle, gotPublisher, gotID, episode)
		}
	}

	scopeA := filepath.Join(root, "A")
	outage := errors.New("directory unavailable")
	p.search = func(SearchQuery) ([]SearchResult, error) { return nil, outage }
	scan(scopeA, 0)
	p.search = func(SearchQuery) ([]SearchResult, error) { return nil, nil }
	scan(scopeA, 0)
	check(a, "Local title", "", 0)

	p.search = func(q SearchQuery) ([]SearchResult, error) {
		if q.Title != "Field Notes" || q.ContentType != "podcast" || q.Author != "" || q.Year != 0 || len(q.ProviderIDs) != 0 {
			t.Fatalf("expected only the scanned search term: %+v", q)
		}
		return results, nil
	}
	candidates, err := f.service.SearchAndNormalize(ctx, SearchQuery{ContentType: "podcast", Title: "Field Notes"}, folder)
	if err != nil || len(candidates) != 2 || candidates[0].Publisher != first.ArtistName || candidates[0].ImageURL != *first.Cover ||
		candidates[1].ProviderIDs[PodcastProviderID] != "12" {
		t.Fatalf("directory order or candidate details lost: %+v, %v", candidates, err)
	}
	scan(scopeA, 1)
	check(a, first.Title, first.ArtistName, first.ID)
	check(b, "Local title", "", 0)

	// Complete the curator's request while the first automatic search is in flight.
	p.search = func(SearchQuery) ([]SearchResult, error) {
		if err := selectSecond(ctx, b); err != nil {
			t.Fatal(err)
		}
		return results, nil
	}
	scan(root, 0)
	check(b, second.Title, second.ArtistName, second.ID)
	denied := access.WithMetadataCurationAuthorizer(ctx, (access.MetadataCurationScope{LibraryIDs: []int{}}).Authorizer())
	if err := selectSecond(denied, a); !errors.Is(err, access.ErrMetadataCurationScope) {
		t.Fatalf("out-of-scope curator: %v", err)
	}
	check(a, first.Title, first.ArtistName, first.ID)
	if err := selectSecond(ctx, a); err != nil {
		t.Fatal(err)
	}
	// Both local shows now describe the same collection, with separate episodes.
	check(a, second.Title, second.ArtistName, second.ID)
	check(b, second.Title, second.ArtistName, second.ID)
	p.search = func(SearchQuery) ([]SearchResult, error) { t.Fatal("matched show was searched again"); return nil, nil }
	scan(root, 0)
	refresh := func() error {
		_, err := f.service.ProcessWithProviders(ctx, ProcessRequest{Mode: ModeManualRefresh, ContentID: a, FolderID: strconv.Itoa(folder)}, chain)
		return err
	}
	p.lookup = func(MetadataRequest) (*MetadataResult, error) { return nil, outage }
	if err := refresh(); !errors.Is(err, outage) {
		t.Fatalf("refresh during outage: %v", err)
	}
	p.lookup = func(MetadataRequest) (*MetadataResult, error) { return nil, nil }
	if err := refresh(); !errors.Is(err, ErrMetadataNotFound) {
		t.Fatalf("refresh after collection disappears: %v", err)
	}
	check(a, second.Title, second.ArtistName, second.ID)
	// Even reselecting the same ID supersedes an earlier by-ID response.
	p.lookup = func(r MetadataRequest) (*MetadataResult, error) {
		stale := *second
		second.ArtistName = "Updated publisher"
		p.lookup = lookupID
		if err := selectSecond(ctx, a); err != nil {
			t.Fatal(err)
		}
		return &MetadataResult{Podcast: &stale}, nil
	}
	if err := refresh(); err != nil {
		t.Fatal(err)
	}
	check(a, second.Title, "Updated publisher", second.ID)
	check(b, second.Title, "Second publisher", second.ID)
	second.Title = "Renamed show"
	if err := refresh(); err != nil {
		t.Fatal(err)
	}
	check(a, "Renamed show", "Updated publisher", second.ID)
}
