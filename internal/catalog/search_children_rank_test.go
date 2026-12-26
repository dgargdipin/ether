package catalog

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// A library holds many episodes called "Home". Beside films and shows they
// rank by 0.4.1's discounted score, so Home Alone is not behind all of them.
// Searches for episodes alone, and for films and shows alone, stay as they
// were.
func TestEpisodesDoNotLeadAMixedSearchByName(t *testing.T) {
	c := newChunkTestCatalog(t)
	aired := c.now().Add(-72 * time.Hour)
	titles := []core.Title{
		{Key: core.MovieKey(1), Title: "Home", VoteCount: 4400, Popularity: 8},
		{Key: core.MovieKey(2), Title: "Home", VoteCount: 2},
		{Key: core.MovieKey(3), Title: "Home Alone", VoteCount: 13400, Popularity: 120},
		{Key: core.MovieKey(4), Title: "The Long Way Home", VoteCount: 9000, Popularity: 30},
		{Key: core.ShowKey(5), Title: "Home", VoteCount: 17, Popularity: 3},
		{Key: core.ShowKey(6), Title: "Homeland", VoteCount: 2800, Popularity: 40},
	}
	for i := range titles {
		titles[i].Type = core.TypeMovie
		if titles[i].Key.Kind() == core.KindShow {
			titles[i].Type = core.TypeShow
		}
	}
	// More of them than a page reads completely (storedPostingCompleteRead),
	// and better known than the second film.
	const episodes = 300
	for i := range episodes {
		show, name := int64(100+i), "Home"
		if i == 7 {
			name = "Ozymandias"
		}
		titles = append(titles,
			core.Title{Key: core.ShowKey(show), Type: core.TypeShow, Title: fmt.Sprintf("Serial %d", show), Popularity: 1},
			core.Title{Key: core.EpisodeKey(show, 1, 1), Type: core.TypeEpisode, Title: name, ShowKey: core.ShowKey(show),
				ParentKey: core.SeasonKey(show, 1), ItemIndex: 1, VoteCount: 20 + i})
	}
	for i := range titles {
		titles[i].Released = aired
	}
	if err := c.upsertMany(t.Context(), titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	search := func(query string, offset, limit int, types ...core.MediaType) core.CanonicalSearchPage {
		t.Helper()
		var filters []core.Filter
		for _, typ := range types {
			filters = append(filters, core.Filter{Type: typ})
		}
		page, handled, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(ctx), query, types, filters,
			core.SearchPageOrder{}, offset, limit, nil, nil, nil, nil)
		if err != nil || !handled {
			t.Fatalf("%q: handled %t, %v", query, handled, err)
		}
		return page
	}
	names := func(items []core.Title) (out []string) {
		for _, item := range items {
			out = append(out, string(item.Type)+" "+item.Title)
		}
		return out
	}
	all := []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode}
	want := []string{"movie Home", "show Home", "movie Home", "movie Home Alone", "show Homeland"}
	for _, ranked := range []bool{true, false} {
		ctx = t.Context()
		if !ranked {
			// The ranking an update uses until every posting has its rank.
			ctx = reqmemo.With(ctx)
			_, _ = reqmemo.Do(ctx, storedRankReadyKey, func() (bool, error) { return false, nil })
		}
		if c.storedRankReady(ctx) != ranked {
			t.Fatalf("stored ranks in use: %t, want %t", !ranked, ranked)
		}
		whole := search("home", 0, 400, all...)
		if got := names(whole.Items); len(got) < 6 || !slices.Equal(got[:5], want) || got[5] != "episode Home" {
			t.Fatalf("ranked %t, home: %q, want %q and then the episodes", ranked, got[:min(8, len(got))], want)
		}
		if whole.Total != len(whole.Items) || whole.Total != episodes-1+6 || whole.ExactTitlePrefix != 3 || !whole.Named {
			t.Errorf("ranked %t, home: total %d of %d, exact prefix %d, named %t", ranked, whole.Total, len(whole.Items), whole.ExactTitlePrefix, whole.Named)
		}
		kept := slices.Clone(whole.Items)
		RankTitleNames("home", kept)
		if !slices.Equal(names(kept), names(whole.Items)) {
			t.Errorf("ranked %t: ordering the page by name again moves titles: %q", ranked, names(kept)[:8])
		}
		if got := names(search("ozymandias", 0, 10, all...).Items); len(got) != 1 || got[0] != "episode Ozymandias" {
			t.Errorf("ranked %t, an episode by its name: %q", ranked, got)
		}
		if page := search("home", 0, 10, core.TypeEpisode); page.ExactTitlePrefix != episodes-1 {
			t.Errorf("ranked %t, episodes alone: exact prefix %d, want %d", ranked, page.ExactTitlePrefix, episodes-1)
		}
		if got := names(search("home", 0, 10, core.TypeMovie, core.TypeShow).Items); !slices.Equal(got[:5], want) {
			t.Errorf("ranked %t, films and shows alone: %q", ranked, got)
		}
		if !ranked {
			continue // it pages long lists only roughly, for one kind too
		}
		var paged []core.RatingKey
		for offset := 0; offset < whole.Total; offset += 40 {
			page := search("home", offset, 40, all...)
			if page.Total != whole.Total || page.ExactTitlePrefix != 3 {
				t.Fatalf("ranked %t, page at %d: total %d, exact prefix %d", ranked, offset, page.Total, page.ExactTitlePrefix)
			}
			for _, item := range page.Items {
				paged = append(paged, item.Key)
			}
		}
		var once []core.RatingKey
		for _, item := range whole.Items {
			once = append(once, item.Key)
		}
		if !slices.Equal(paged, once) {
			t.Errorf("ranked %t: pages of 40 differ from one page: %d and %d titles", ranked, len(paged), len(once))
		}
	}
}
