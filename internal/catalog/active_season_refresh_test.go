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

type activeSeasonProvider struct {
	TMDB
	stale, details *tmdb.SeasonDetails
	calls          atomic.Int32
}

func (p *activeSeasonProvider) TVDetails(_ context.Context, id int64) (*tmdb.TVDetails, error) {
	return &tmdb.TVDetails{
		TVShow: tmdb.TVShow{ID: id, Name: "Dragon Ball Super: Beerus", FirstAirDate: "2026-12-06"},
		Status: "Returning Series", NumberOfSeasons: 1,
		Seasons: []tmdb.SeasonSummary{tmdbSeasonSummary(p.stale)},
	}, nil
}

func (p *activeSeasonProvider) SeasonDetails(context.Context, int64, int) (*tmdb.SeasonDetails, error) {
	return p.stale, nil
}

func (p *activeSeasonProvider) SeasonDetailsFresh(context.Context, int64, int) (*tmdb.SeasonDetails, error) {
	p.calls.Add(1)
	return p.details, nil
}

func TestOpenActiveShowOrSeasonRepairsAiredEpisodeGap(t *testing.T) {
	for name, parent := range map[string]core.RatingKey{"show": core.ShowKey(42), "season": core.SeasonKey(42, 1)} {
		t.Run(name, func(t *testing.T) {
			ctx := WithReadWaitBudget(context.Background(), 0)
			now := time.Date(2026, 12, 12, 23, 55, 0, 0, time.UTC)
			episode := func(n int, title, date string) tmdb.Episode {
				return tmdb.Episode{SeasonNumber: 1, EpisodeNumber: n, Name: title, AirDate: date}
			}
			stale := tmdb.SeasonDetails{SeasonNumber: 1, Name: "Season 1", AirDate: "2026-12-06", Episodes: []tmdb.Episode{
				episode(9, "Clash 'F'", "2026-12-06"), episode(11, "Climax 'F'", "2026-12-21"),
			}}
			updated := stale
			updated.Episodes = []tmdb.Episode{stale.Episodes[0], episode(10, "Gold 'F'", "2026-12-13"), stale.Episodes[1]}
			provider := &activeSeasonProvider{stale: &stale, details: &updated}
			c, err := New(store.OpenTest(t), provider, config.Catalog{RefreshInterval: config.Duration(24 * time.Hour)}, nil, WithNow(func() time.Time { return now }))
			if err != nil {
				t.Fatal(err)
			}
			defer c.WaitRefreshes()
			show := core.Title{Key: core.ShowKey(42), IDs: core.IDs{TMDB: 42}, Type: core.TypeShow,
				Title: "Dragon Ball Super: Beerus", Status: "Returning Series", ChildCount: 1, Released: now.AddDate(0, 0, -14)}
			if err := c.UpsertDetailedTitle(ctx, show); err != nil {
				t.Fatal(err)
			}
			if err := c.storeSeasonDetails(ctx, &show, &stale, false); err != nil {
				t.Fatal(err)
			}
			if page, err := c.seasonEpisodeQuery(ctx, 42, 1, 0, 10); err != nil || len(page.Items) != 1 || page.Items[0].Episode != 9 {
				t.Fatalf("stored page before refresh: %+v, %v", page, err)
			}

			openedAt := now.AddDate(0, 0, 3)
			c.SetNow(func() time.Time { return openedAt })
			for range 2 {
				if _, err := c.Get(core.WithColdDetail(ctx, parent), parent); err != nil {
					t.Fatal(err)
				}
				c.WaitRefreshes()
			}
			page, err := c.SeasonEpisodePage(ctx, show.Key, 1, 0, 10)
			if err != nil || len(page.Items) != 2 || page.Items[1].Episode != 10 || page.Items[1].Title != "Gold 'F'" {
				t.Fatalf("episode 10 did not appear after opening %s: %+v, %v", parent, page, err)
			}
			c.WaitRefreshes()
			if got := provider.calls.Load(); got != 1 {
				t.Fatalf("season fetches = %d, want 1", got)
			}
		})
	}
}

func TestActiveSeasonDueAtAirDateAndAfterCatchUpInterval(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	c := &Catalog{staleAfter: 24 * time.Hour}
	c.SetNow(func() time.Time { return now })
	for _, tt := range []struct {
		name           string
		checked, aired time.Time
		latest         time.Time
		want           bool
	}{
		{"an episode just aired", now.Add(-time.Minute), now, now.AddDate(0, 0, 7), true},
		{"already checked", now, now, now.AddDate(0, 0, 7), false},
		{"caught up and due", now.Add(-15 * time.Minute), now.Add(-time.Hour), now.Add(-time.Hour), true},
		{"caught up and recently checked", now.Add(-time.Minute), now.Add(-time.Hour), now.Add(-time.Hour), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := c.activeSeasonDue(tt.checked, tt.aired.Unix(), tt.latest.Unix()); got != tt.want {
				t.Fatalf("due = %v, want %v", got, tt.want)
			}
		})
	}
}
