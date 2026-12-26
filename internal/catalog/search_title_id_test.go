package catalog

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func TestParseSearchTitleIDForms(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  searchTitleID
	}{
		{"tt0103775", searchTitleID{imdb: "tt0103775"}},
		{"tmdb:tv:43798", searchTitleID{tmdb: 43798, typ: core.TypeShow}},
		{"https://www.themoviedb.org/tv/43798-bastard", searchTitleID{tmdb: 43798, typ: core.TypeShow}},
		{"tvdb:78922", searchTitleID{tvdb: 78922, typ: core.TypeShow}},
		{"https://thetvdb.com/dereferrer/series/78922", searchTitleID{tvdb: 78922, typ: core.TypeShow}},
		{"https://thetvdb.com/?tab=series&id=78922", searchTitleID{tvdb: 78922, typ: core.TypeShow}},
		{"thetvdb.com/series/bastard", searchTitleID{rejectedLink: true}},
		{"thetvdb.com/series/bastard?tab=series&id=78922", searchTitleID{rejectedLink: true}},
		{"thetvdb.com/index.php?tab=series&id=78922", searchTitleID{tvdb: 78922, typ: core.TypeShow}},
		{"thetvdb.com/?tab=series&id=78922&id=42", searchTitleID{rejectedLink: true}},
		{"anilist:5114", searchTitleID{anime: "anilist", animeID: 5114}},
		{"MAL:5114", searchTitleID{anime: "mal", animeID: 5114}},
		{"https://anilist.co/anime/5114/Fullmetal-Alchemist-Brotherhood/", searchTitleID{anime: "anilist", animeID: 5114}},
		{"https://myanimelist.net/anime/5114/Fullmetal_Alchemist__Brotherhood", searchTitleID{anime: "mal", animeID: 5114}},
		{"https://anidb.net/anime/6107", searchTitleID{anime: "anidb", animeID: 6107}},
		{"anidb.net/a6107", searchTitleID{anime: "anidb", animeID: 6107}},
		{"https://kitsu.app/anime/3936", searchTitleID{anime: "kitsu", animeID: 3936}},
		{"https://kitsu.io/anime/fullmetal-alchemist-brotherhood", searchTitleID{rejectedLink: true}},
		{"nm0000138", searchTitleID{personIMDB: "nm0000138"}},
		{"https://www.imdb.com/name/nm0000138/", searchTitleID{personIMDB: "nm0000138"}},
		{"https://m.imdb.com/name/nm0000138/?ref_=nv_sr_srsg_0", searchTitleID{personIMDB: "nm0000138"}},
		{"https://www.themoviedb.org/person/6193-leonardo-dicaprio", searchTitleID{personTMDB: 6193}},
		{"tmdb:person:6193", searchTitleID{personTMDB: 6193}},
		{"tmdb:person:abc", searchTitleID{rejectedLink: true}},
		{"imdb.com/name/leonardo", searchTitleID{rejectedLink: true}},
		{"anilist:0", searchTitleID{}},
		{"tvdb:abc", searchTitleID{}},
		{"bastard", searchTitleID{}},
		{"anilist.co/user", searchTitleID{rejectedLink: true}},
	} {
		if got := parseSearchTitleID(tc.query); got != tc.want {
			t.Errorf("parseSearchTitleID(%q) = %+v, want %+v", tc.query, got, tc.want)
		}
	}
}

type titleIDTestTMDB struct {
	gateTMDB
	calls atomic.Int32
}

func (f *titleIDTestTMDB) FindByExternalID(_ context.Context, source, id string) (*tmdb.FindResult, error) {
	f.calls.Add(1)
	if source != "tvdb_id" {
		return nil, core.ErrNotFound
	}
	switch id {
	case "10":
		return &tmdb.FindResult{TVResults: []tmdb.TVShow{{ID: 100, Name: "One Show", FirstAirDate: "2000-01-01"}}}, nil
	case "20":
		return &tmdb.FindResult{TVResults: []tmdb.TVShow{{ID: 200}, {ID: 201}}}, nil
	default:
		return nil, core.ErrNotFound
	}
}

func TestTVDBSearchUsesLocalIdentityAndCachesRemoteResults(t *testing.T) {
	fake := &titleIDTestTMDB{}
	c, err := New(store.OpenTest(t), fake, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	ctx := core.WithSearchOfferWork(core.WithExplicitSearch(t.Context()))
	for _, m := range []struct {
		tmdb, tvdb int64
		adult      bool
	}{
		{300, 30, false},
		{400, 40, false},
		{401, 40, true},
	} {
		title := core.Title{
			Key: core.ShowKey(m.tmdb), Type: core.TypeShow, Title: "Local show",
			IDs: core.IDs{TMDB: m.tmdb, TVDB: m.tvdb}, Adult: m.adult,
			Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		query string
		tmdb  int64
		calls int32
	}{
		{"tvdb:30", 300, 0},
		{"tvdb:40", 0, 0},
		{"https://thetvdb.com/series/one-show", 0, 0},
		{"kitsu:124", 0, 0},
		{"tvdb:10", 100, 1},
		{"https://thetvdb.com/dereferrer/series/10", 100, 1},
		{"tvdb:20", 0, 2},
		{"tvdb:20", 0, 2},
	} {
		hits, err := c.Search(ctx, tc.query, []core.MediaType{core.TypeShow}, 10)
		if err != nil {
			t.Fatalf("%s: %v", tc.query, err)
		}
		if tc.tmdb == 0 && len(hits) != 0 ||
			tc.tmdb != 0 && (len(hits) != 1 || hits[0].IDs.TMDB != tc.tmdb) {
			t.Errorf("%s: got %+v, want TMDB %d", tc.query, hits, tc.tmdb)
		}
		if calls := fake.calls.Load(); calls != tc.calls {
			t.Errorf("%s: got %d TMDB find requests, want %d", tc.query, calls, tc.calls)
		}
	}
}
