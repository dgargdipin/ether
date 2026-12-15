package availability

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func (x *fixture) cycleFor(t *testing.T, d time.Duration) {
	t.Helper()
	for end := x.now.Add(d); x.now.Before(end); x.now = x.now.Add(time.Minute) {
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlayableDiscoveryIgnoresPreviouslyScheduledTitleSearches(t *testing.T) {
	x := setup(t)
	ctx := t.Context()
	x.c.Availability.Mode = config.ModePlayable
	movie := x.cat.titles[core.MovieKey(1)]
	episode := core.Title{
		Key: core.EpisodeKey(2, 1, 1), Type: core.TypeEpisode,
		Title: "Episode", ShowTitle: "Series", Season: 1, Episode: 1, Released: movie.Released,
	}
	x.cat.titles[episode.Key] = episode
	x.s.d.Search = func(context.Context, core.SearchRequest) ([]core.Release, error) {
		t.Fatal("playable discovery searched for a title")
		return nil, nil
	}
	gp := x.s.currentGatePolicy()
	for _, title := range []core.Title{movie, episode} {
		_, err := x.s.db.ExecContext(ctx, `INSERT INTO availability_title_checks(rating_key,kind,next_check,anchor_ts,gate_policy) VALUES(?,?,?,?,?)`,
			int64(title.Key), string(title.Type), x.now.Unix(), title.Released.Unix(), gp)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := x.s.PagingFilter(ctx, core.Filter{Type: core.TypeMovie}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.s.WatchlistEvidence(ctx, &movie); err != nil {
		t.Fatal(err)
	}
	x.cycleFor(t, 3*time.Hour)
}

func TestWatchlistCarriesGateAfterFeedGenerationChange(t *testing.T) {
	x := setup(t)
	x.s.d.Search = func(context.Context, core.SearchRequest) ([]core.Release, error) {
		t.Fatal("the carried gate triggered a fresh search")
		return nil, nil
	}
	x.c.Availability.MovieMode = config.ModePlayable
	ctx := t.Context()
	title := x.cat.titles[core.MovieKey(1)]
	if err := x.s.openGate(ctx, x.s.currentGatePolicy(), title.Key, x.f.sources[0].ID, x.now.Unix()); err != nil {
		t.Fatal(err)
	}
	x.f.sources[0].Generation = "replacement"
	ready, handled, err := x.s.WatchlistEvidence(ctx, &title)
	if err != nil || !ready || !handled {
		t.Fatalf("watchlist result ready=%v handled=%v err=%v", ready, handled, err)
	}
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
}
