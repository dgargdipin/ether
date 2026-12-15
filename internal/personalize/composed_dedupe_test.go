package personalize

import (
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestComposedHomeDedupe(t *testing.T) {
	episode := core.Title{Key: core.EpisodeKey(1, 1, 1), Type: core.TypeEpisode}
	next := core.Title{Key: core.EpisodeKey(1, 1, 2), Type: core.TypeEpisode}
	other := core.Title{Key: core.EpisodeKey(2, 1, 1), Type: core.TypeEpisode}
	movie := core.Title{Key: core.MovieKey(3), Type: core.TypeMovie}
	second := core.Title{Key: core.MovieKey(4), Type: core.TypeMovie}
	row := func(id, kind string, items ...core.Title) core.HomeRow {
		return core.HomeRow{HubID: id, Kind: kind, Items: items, Hub: core.Hub{Items: items, ItemCount: len(items)}}
	}
	for _, availabilityFirst := range []bool{true, false} {
		availability := row("availability.movies", KindNewlyAvailMovies, movie)
		discovery := row("movie.new", KindNewReleases, movie, second)
		rows := []core.HomeRow{
			row("home.ondeck", KindUpNext, episode, next, other),
			row("home.continue", KindContinue, episode),
			availability, discovery,
		}
		rows[0].Look.SkipRepeats = true
		rows[2].Look.SkipRepeats = true
		rows[3].Look.SkipRepeats = true
		if !availabilityFirst {
			rows[2], rows[3] = rows[3], rows[2]
		}
		got := dedupeComposedRows(rows, nil, true)
		if !reflect.DeepEqual(got[0].Items, []core.Title{other}) || got[0].Hub.ItemCount != 1 ||
			!reflect.DeepEqual(got[1].Items, []core.Title{episode}) {
			t.Fatalf("unexpected continuation rows: %v, %v", got[0].Items, got[1].Items)
		}
		if got[2].Items[0].Key != movie.Key || (availabilityFirst && !reflect.DeepEqual(got[3].Items, []core.Title{second})) ||
			(!availabilityFirst && (!got[3].Hidden || len(got[3].Items) != 0)) {
			t.Fatalf("availability first %t: unexpected movie rows", availabilityFirst)
		}
	}
	hidden := row("home.continue", KindContinue, episode)
	hidden.Hidden = true
	whole := row("movie.new", KindNewReleases, movie)
	got := dedupeComposedRows([]core.HomeRow{hidden, row("home.ondeck", KindUpNext, next),
		row("availability.movies", KindNewlyAvailMovies, movie), whole}, nil, true)
	if len(got[1].Items) != 1 || len(got[3].Items) != 1 {
		t.Fatal("a hidden resume row and a keep-whole row must retain their original behavior")
	}
}

func TestListDedupeBackfillsFromItsOwnSource(t *testing.T) {
	movies := make([]core.Title, 10)
	for i := range movies {
		movies[i] = core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie}
	}
	rows := []core.HomeRow{
		{Slot: 1, HubID: "first", Items: movies[:3]},
		{Slot: 2, HubID: "trending", Look: core.RowLook{SkipRepeats: true}, Kind: KindTrending, Items: movies[:6],
			Hub: core.Hub{Items: movies[:6], Backfill: movies[6:9], ItemCount: 6}},
		{Slot: 3, HubID: "stock", Look: core.RowLook{SkipRepeats: true}, Kind: KindNewReleases, Items: movies[4:9],
			Hub: core.Hub{Items: movies[4:9], Backfill: movies[9:], ItemCount: 5}},
	}
	got := dedupeListTitles(rows, nil)
	if !reflect.DeepEqual(got[1].Items, movies[3:9]) {
		t.Fatalf("trending did not fill all six spots with unique titles: %v", got[1].Items)
	}
	if !reflect.DeepEqual(got[2].Items, movies[4:9]) {
		t.Fatalf("exhausted source should retain its original row: %v", got[2].Items)
	}
}
