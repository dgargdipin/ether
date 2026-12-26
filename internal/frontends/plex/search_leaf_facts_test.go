package plex

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type searchLeafCatalog struct {
	*fakeCatalog
	prepared [][]core.RatingKey
}

func (c *searchLeafCatalog) PrepareSearchLeafFacts(ctx context.Context, shows []core.RatingKey) context.Context {
	c.prepared = append(c.prepared, slices.Clone(shows))
	return ctx
}

func TestPlexSearchPreparesLeafFallbackForWatchedSeries(t *testing.T) {
	cat := &searchLeafCatalog{fakeCatalog: &fakeCatalog{
		titles:   map[core.RatingKey]core.Title{},
		children: map[core.RatingKey][]core.RatingKey{},
	}}
	var watched []core.RatingKey
	for _, id := range []int64{70, 71, 72} {
		show, season, episode := breakingBad, bbS1, bbE1
		show.Key, show.IDs, show.Title = core.ShowKey(id), core.IDs{TMDB: id}, "Shared Search Series"
		season.Key, season.ShowKey, season.ShowIDs = core.SeasonKey(id, 1), show.Key, show.IDs
		episode.Key, episode.ShowKey, episode.ShowIDs = core.EpisodeKey(id, 1, 1), show.Key, show.IDs
		cat.titles[show.Key], cat.titles[season.Key], cat.titles[episode.Key] = show, season, episode
		cat.children[show.Key], cat.children[season.Key] = []core.RatingKey{season.Key}, []core.RatingKey{episode.Key}
		if id != 72 {
			watched = append(watched, episode.Key)
		}
	}
	f := newFixture(func(d *testServerDeps) { d.Catalog = cat })
	defer f.srv.Close()
	for _, key := range watched {
		f.state.set(ownerUser.ID, core.WatchStatus{Key: key, ViewCount: 1})
	}
	want := []core.RatingKey{core.ShowKey(70), core.ShowKey(71)}
	for _, path := range []string{"/search", "/library/search", "/hubs/search"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			t.Run(method+" "+path, func(t *testing.T) {
				cat.prepared = nil
				resp := f.request(t, method, path+"?query=Shared+Search+Series", map[string]string{
					"X-Plex-Token": ownerToken, "Accept": "application/json",
				})
				if resp.Code != http.StatusOK {
					t.Fatalf("status = %d: %s", resp.Code, resp.Body)
				}
				if len(cat.prepared) != 1 {
					t.Fatalf("got %v, want one batch containing %v", cat.prepared, want)
				}
				slices.Sort(cat.prepared[0])
				if !slices.Equal(cat.prepared[0], want) {
					t.Fatalf("prepared %v, want %v", cat.prepared[0], want)
				}
			})
		}
	}
}
