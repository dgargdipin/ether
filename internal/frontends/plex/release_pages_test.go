package plex

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type recordingReleasePages struct {
	testEditions
	hubs, detailed [][]frontend.RatingKey
}

func (p *recordingReleasePages) WithHubReleaseSetPage(ctx context.Context, titles []frontend.Title) context.Context {
	p.hubs = append(p.hubs, releasePageKeys(titles))
	return ctx
}

func (p *recordingReleasePages) WithOnDeckReleasePage(ctx context.Context, titles []frontend.Title) context.Context {
	p.detailed = append(p.detailed, releasePageKeys(titles))
	return ctx
}

func releasePageKeys(titles []frontend.Title) []frontend.RatingKey {
	keys := make([]frontend.RatingKey, 0, len(titles))
	for _, title := range titles {
		keys = append(keys, title.Key)
	}
	return keys
}

func TestPromotedHubReleaseSetsUseAdmittedCards(t *testing.T) {
	hidden := fightClub
	hidden.Key = frontend.MovieKey(88)
	hidden.Title = "Hidden Feature"
	viewer := friendUser
	viewer.MaxContentRating = "PG"
	movie := fightClub
	movie.ContentRating = "PG"
	other := alien
	other.ContentRating = "G"
	f := newFixture(func(d *testServerDeps) {
		setDepsAuth(d, &fakeAuth{users: map[string]frontend.User{friendToken: viewer}})
		catalog := d.Catalog.(*fakeCatalog)
		catalog.titles[hidden.Key] = hidden
		catalog.titles[movie.Key] = movie
		catalog.titles[other.Key] = other
		rows := d.Recommender.(*fakeRecommender)
		rows.home[0].Items = []frontend.Title{movie, hidden, other}
	})
	defer f.srv.Close()
	pages := &recordingReleasePages{testEditions: testEditions{src: &fakeVariantResolver{}}}
	f.srv.setVariants(pages)
	res := f.get(t, "/hubs/promoted?excludeContinueWatching=1", "Accept", "application/json", "X-Plex-Token", friendToken)
	if body := res.Body.String(); res.Code != http.StatusOK || strings.Contains(body, hidden.Title) ||
		!strings.Contains(body, movie.Title) || !strings.Contains(body, other.Title) {
		t.Fatalf("promoted hubs: %d %s", res.Code, res.Body)
	}
	want := []frontend.RatingKey{movie.Key, other.Key}
	if len(pages.hubs) != 1 || !slices.Equal(pages.hubs[0], want) || len(pages.detailed) != 0 {
		t.Fatalf("release sets = %v, detailed = %v, want one hub batch %v", pages.hubs, pages.detailed, want)
	}
}

func TestPlayQueueBatchesDetailedReleasePage(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	pages := &recordingReleasePages{testEditions: testEditions{src: &fakeVariantResolver{}}}
	f.srv.setVariants(pages)
	uri := "server://0123456789abcdef0123456789abcdef01234567/com.plexapp.plugins.library/library/metadata/" + bbS1.Key.String()
	res := f.request(t, http.MethodPost, "/playQueues?type=video&uri="+urlEsc(uri), map[string]string{"Accept": "application/json"})
	if res.Code != http.StatusOK {
		t.Fatalf("queue: %d %s", res.Code, res.Body)
	}
	want := []frontend.RatingKey{bbE1.Key, bbE2.Key}
	if len(pages.detailed) != 1 || !slices.Equal(pages.detailed[0], want) || len(pages.hubs) != 0 {
		t.Fatalf("detailed releases = %v, hub release sets = %v, want one detailed batch %v", pages.detailed, pages.hubs, want)
	}
}
