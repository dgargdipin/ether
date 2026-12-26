package catalog

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type continueTMDB struct {
	TMDB
	t *testing.T
}

func (f *continueTMDB) SeasonDetails(context.Context, int64, int) (*tmdb.SeasonDetails, error) {
	f.t.Error("Continue Episodes accessed the metadata provider")
	return nil, core.ErrUnsupported
}

// Continue Watching reads the local catalogue and excludes announced episodes.
func TestContinueUsesStoredEpisodes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		season int
		air    string
		want   bool
	}{
		{"same season", 1, "2025-01-01", true},
		{"season boundary", 2, "2025-01-01", true},
		{"unaired", 1, "2027-01-01", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			db := store.OpenTest(t)
			c, err := New(db, &continueTMDB{t: t}, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
			if err != nil {
				t.Fatal(err)
			}
			show := core.Title{Key: core.ShowKey(100), Type: core.TypeShow, Title: "Show", Status: "Returning Series", Released: now.AddDate(-1, 0, 0)}
			if err := c.upsert(ctx, show, upsertOpts{detail: true}); err != nil {
				t.Fatal(err)
			}
			for season := 1; season <= tc.season; season++ {
				title := core.Title{Key: core.SeasonKey(100, season), Type: core.TypeSeason, ShowKey: show.Key, Season: season, Released: show.Released}
				if err := c.upsert(ctx, title, upsertOpts{detail: season == 1}); err != nil {
					t.Fatal(err)
				}
			}
			prior := core.EpisodeKey(100, 1, 1)
			if err := c.upsert(ctx, core.Title{Key: prior, Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: 1, Released: show.Released}, upsertOpts{}); err != nil {
				t.Fatal(err)
			}
			got, err := c.ContinueEpisodes(ctx, []core.RatingKey{prior})
			if err != nil || len(got) != 0 {
				t.Fatalf("cold read: %v %v", got, err)
			}
			number := 2
			if tc.season == 2 {
				number = 1
			}
			next := core.Title{Key: core.EpisodeKey(100, tc.season, number), Type: core.TypeEpisode, ShowKey: show.Key,
				Season: tc.season, Episode: number, Released: metadataDate(tc.air)}
			if err := c.upsert(ctx, next, upsertOpts{detail: true}); err != nil {
				t.Fatal(err)
			}
			got, err = c.ContinueEpisodes(ctx, []core.RatingKey{prior})
			if err != nil {
				t.Fatal(err)
			}
			if (got[prior] != nil) != tc.want {
				t.Fatalf("after hydration: %v, want episode=%v", got, tc.want)
			}
		})
	}
}

func TestStoredSuccessorsBatchFirstAndRetryOnlyRejectedAnchors(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	past, future := now.AddDate(0, 0, -1), now.AddDate(0, 0, 1)
	var anchors []core.RatingKey
	var titles []core.Title
	for _, id := range []int64{101, 102, 103} {
		show := core.ShowKey(id)
		titles = append(titles, core.Title{Key: show, Type: core.TypeShow, Released: past})
		anchors = append(anchors, core.EpisodeKey(id, 1, 1))
		for number := 1; number <= 10; number++ {
			released := past
			if id == 103 && number >= 2 && number <= 9 {
				released = future
			}
			titles = append(titles, core.Title{Key: core.EpisodeKey(id, 1, number), Type: core.TypeEpisode,
				ShowKey: show, Season: 1, Episode: number, Released: released})
		}
	}
	if err := c.UpsertDetailedTitles(ctx, titles); err != nil {
		t.Fatal(err)
	}
	rejected := core.EpisodeKey(102, 1, 2)
	var batches [][]core.RatingKey
	got, err := c.nextStoredEpisodes(ctx, anchors, nil, func(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
		batches = append(batches, keys)
		rows, err := c.storedSuccessorDetails(ctx, keys)
		for i := range rows {
			if rows[i].Key == rejected {
				// An effective order can supply a later date than the
				// stored coordinates used by the initial SQL window.
				rows[i].Released, rows[i].EpisodeAirDate = future, future
			}
		}
		return rows, err
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []core.RatingKey{core.EpisodeKey(101, 1, 2), core.EpisodeKey(102, 1, 3)} {
		if row := got[anchors[i]]; row == nil || row.Key != want {
			t.Fatalf("anchor %v: got %+v, want %v", anchors[i], row, want)
		}
	}
	if got[anchors[2]] != nil {
		t.Fatal("canonical successor went beyond the original eight positions")
	}
	if len(batches) != 2 || len(batches[0]) != 2 || len(batches[1]) != 8 {
		t.Fatalf("hydration batches = %v, want two first candidates then one anchor's full window", batches)
	}
	for _, key := range batches[1] {
		if key.TMDB() != 102 {
			t.Fatalf("retried an already resolved anchor: %v", batches[1])
		}
	}
	now = future
	got, err = c.NextStoredEpisodes(ctx, anchors[2:])
	if row := got[anchors[2]]; err != nil || row == nil || row.Key != core.EpisodeKey(103, 1, 2) {
		t.Fatalf("first newly aired episode: got %+v, err %v", row, err)
	}
}

func TestStoredSuccessorProviderWindowUsesStoryOrderAndAirDate(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	past, future := now.AddDate(0, 0, -1), now.AddDate(0, 0, 1)
	const showID = 104
	show := core.ShowKey(showID)
	if err := c.upsert(ctx, core.Title{Key: show, Type: core.TypeShow, Released: past}, upsertOpts{}); err != nil {
		t.Fatal(err)
	}
	// The mapped anchor is canonical E11. In story order it is followed
	// by eight unaired episodes and then canonical E1.
	for position, number := range []int{11, 10, 9, 8, 7, 6, 5, 4, 3, 1} {
		key := core.EpisodeKey(showID, 1, number)
		if err := c.upsert(ctx, core.Title{Key: key, Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: number, Released: past}, upsertOpts{}); err != nil {
			t.Fatal(err)
		}
		airDate := future
		if number == 11 || number == 1 {
			airDate = past
		}
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_order_episodes
 (show_key,provider,order_kind,season,episode,episode_key,absolute,air_date)
 VALUES (?,'tvdb','dvd',1,?,?,?,?)`, show, position+1, key, position+1, airDate.Format(time.DateOnly)); err != nil {
			t.Fatal(err)
		}
	}
	anchor := core.EpisodeKey(showID, 1, 11)
	unmapped := core.EpisodeKey(showID, 1, 2)
	windows := [][]any{
		{anchor, show, 1, 11, "tvdb", "dvd", past.Format(time.DateOnly)},
		{unmapped, show, 1, 2, "tvdb", "dvd", past.AddDate(0, 0, -1).Format(time.DateOnly)},
	}
	for _, firstOnly := range []bool{true, false} {
		got, err := c.storedSuccessorWindows(ctx, windows, nil, false, now, firstOnly)
		if keys := got[anchor]; err != nil || len(keys) != 1 || keys[0] != core.EpisodeKey(showID, 1, 1) {
			t.Fatalf("firstOnly=%t: got %v, err %v", firstOnly, keys, err)
		}
		keys := got[unmapped]
		if len(keys) == 0 || keys[0] != anchor {
			t.Fatalf("firstOnly=%t: air-date fallback got %v, want %v first", firstOnly, keys, anchor)
		}
	}
}

func TestStoredSuccessorAfterSpecialUsesViewersRegularEpisode(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	released := now.AddDate(0, 0, -1)
	const showID = 105
	show := core.ShowKey(showID)
	special := core.EpisodeKey(showID, 0, 1)
	episode := func(n int) core.RatingKey { return core.EpisodeKey(showID, 1, n) }
	titles := []core.Title{
		{Key: show, Type: core.TypeShow, Released: released},
		{Key: special, Type: core.TypeEpisode, ShowKey: show, Episode: 1, Released: released},
	}
	for n := 1; n <= 3; n++ {
		titles = append(titles, core.Title{Key: episode(n), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: n, Released: released})
	}
	if err := c.UpsertDetailedTitles(ctx, titles); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at) VALUES (1,?,1,?)`, episode(2), now.Unix()); err != nil {
		t.Fatal(err)
	}
	windows := [][]any{{special, show, 0, 1, "", "", released.Format(time.DateOnly)}}
	for _, tc := range []struct {
		user int64
		want core.RatingKey
	}{{1, episode(3)}, {2, episode(1)}} {
		got, err := c.storedSuccessorWindows(ctx, windows, &tc.user, false, now, true)
		if keys := got[special]; err != nil || len(keys) != 1 || keys[0] != tc.want {
			t.Fatalf("viewer %d: successors=%v, want [%v], err=%v", tc.user, keys, tc.want, err)
		}
	}
}
