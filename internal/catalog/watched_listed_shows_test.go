package catalog

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestWatchedTitlesLimitsSeriesToListedKeys(t *testing.T) {
	c := newChunkTestCatalog(t)
	requested, partial, fallback, unrelated := core.ShowKey(31), core.ShowKey(32), core.ShowKey(33), core.ShowKey(34)
	for _, episode := range []struct {
		show   core.RatingKey
		number int
		played bool
	}{
		{requested, 1, true},
		{partial, 1, true},
		{partial, 2, false},
		{unrelated, 1, true},
	} {
		key := core.EpisodeKey(episode.show.TMDB(), 1, episode.number)
		if _, err := c.db.Exec(`INSERT INTO catalog_titles(key,type,title,sort_title,show_key,season,episode,released_ts,browsable,adult)
			VALUES(?,'episode','Episode','episode',?,1,?,1600000000,1,0)`, key, episode.show, episode.number); err != nil {
			t.Fatal(err)
		}
		if episode.played {
			if _, err := c.db.Exec(`INSERT INTO state_watch(user_id,rating_key,view_count) VALUES(1,?,1)`, key); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := c.db.Exec(`INSERT INTO state_watch(user_id,rating_key,view_count) VALUES(1,?,1)`, fallback); err != nil {
		t.Fatal(err)
	}
	got, err := c.WatchedTitles(t.Context(), 1, []core.RatingKey{requested, partial, fallback})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[requested] || !got[fallback] {
		t.Fatalf("watched series = %v, want %v and %v", got, requested, fallback)
	}
}
