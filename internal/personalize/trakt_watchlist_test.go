package personalize

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type limitedTrakt struct{ fakeTrakt }

func (f *limitedTrakt) Watchlist(_ context.Context, _ int64, limit int) ([]core.Title, error) {
	return f.watch[:min(limit, len(f.watch))], nil
}

// The row leaves watched titles out after the read, so a short read hid the
// rest of a long list behind them.
func TestTraktWatchlistRowReadsPastItsFirstTitles(t *testing.T) {
	trakt := &limitedTrakt{}
	for i := range 114 {
		key := core.MovieKey(int64(900000 + i))
		trakt.watch = append(trakt.watch, core.Title{Key: key, Type: core.TypeMovie, Title: "Film", IDs: core.IDs{TMDB: key.TMDB()}})
	}
	h := newHarness(t, func(o *Options) { o.Trakt = trakt })
	alice := core.User{ID: 1, Username: "alice"}
	m, err := h.e.buildModel(context.Background(), alice, false)
	if err != nil {
		t.Fatal(err)
	}
	rows := rowsOfKind(m, KindTraktWatch)
	if len(rows) != 1 || len(rows[0].items) != len(trakt.watch) {
		t.Fatalf("rows = %d, want one with %d titles: %+v", len(rows), len(trakt.watch), rows)
	}
}
