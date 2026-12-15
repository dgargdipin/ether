package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/store"
)

// Ratings are cache-only, retain provider identity/scales, and obey the owner's
// enable switch without confusing the single Plex slot choices with Vela's list.
func TestCachedRatingProjection(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Now()
	service := ratings.New(db, ratings.Options{Now: func() time.Time { return now }})
	cfg := ratings.Settings{Enabled: true, Provider: "omdb", APIKey: "offline-key", Critic: "tomatoes", Audience: "imdb", CacheHours: 1}
	if err := service.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie}
	raw := `{"source":{"imdb":"","tmdb":0,"type":"movie"},"badges":[{"source":"imdb","value":8.2,"scale":10,"votes":123},{"source":"tomatoes","value":91,"scale":100,"votes":40,"state":"certified"},{"source":"popcorn","value":59,"scale":100,"votes":30},{"source":"metacritic","value":0,"scale":100,"votes":20},{"source":"letterboxd","value":4.1,"scale":5,"votes":10},{"source":"tmdb","value":83,"scale":100,"votes":70},{"source":"trakt","value":87,"scale":100,"votes":80}]}`
	if _, err := db.ExecContext(ctx, `INSERT INTO ratings_cache(item_key,provider,value,updated) VALUES(?,?,?,?)`, title.Key, "omdb", raw, now.Unix()); err != nil {
		t.Fatal(err)
	}
	s := &surfaceExperience{detail: detailPersonalization{ratings: service}}
	viewer := &core.Viewer{ID: 1}
	got := s.PageCachedRatings(ctx, viewer, []core.Title{title}, false)[title.Key]
	if len(got) != 7 || got[0].Value != 8.2 || got[0].Votes != 123 || got[1].State != "certified" || got[1].Kind != "critic" || got[2].State != "spilled" || got[3].Value != 0 || got[4].Scale != 5 || got[5].Source != "tmdb" || got[5].Votes != 70 || got[6].Source != "trakt" || got[6].Votes != 80 {
		t.Fatal(got)
	}
	cfg.Enabled = false
	if err := service.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if got := s.PageCachedRatings(ctx, viewer, []core.Title{title}, false); len(got) != 0 {
		t.Fatal("disabled ratings leaked", got)
	}
	cfg.Enabled = true
	if err := service.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if got := s.PageCachedRatings(ctx, viewer, []core.Title{title}, false); len(got[title.Key]) != 0 {
		t.Fatal("expired ratings leaked", got)
	}
}

func TestCachedRatingDetailQueuesOnlyBackgroundLookup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	called := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called <- struct{}{}
		<-release
		_, _ = w.Write([]byte(`{"ratings":[{"source":"tomatoes","value":91,"votes":40},{"source":"popcorn","value":87,"votes":500}]}`))
	}))
	defer srv.Close()

	db := store.OpenTest(t)
	service := ratings.New(db, ratings.Options{MDBListBaseURL: srv.URL})
	if err := service.SaveSettings(ctx, ratings.Settings{Enabled: true, Provider: "mdblist", APIKey: "offline-key", Critic: "tomatoes", Audience: "popcorn", CacheHours: 168}); err != nil {
		t.Fatal(err)
	}
	go service.Run(ctx)
	s := &surfaceExperience{detail: detailPersonalization{ratings: service}}
	viewer := &core.Viewer{ID: 1}
	title := core.Title{Key: core.MovieKey(809), Type: core.TypeMovie, IDs: core.IDs{TMDB: 809}}

	page := make([]core.Title, 1600)
	for n := range page {
		page[n] = core.Title{Key: core.MovieKey(int64(n + 1)), Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(n + 1)}}
	}
	if got := s.PageCachedRatings(ctx, viewer, page, false); len(got) != 0 {
		t.Fatal("empty page cache returned ratings", got)
	}
	select {
	case <-called:
		t.Fatal("a library page queued a provider lookup")
	default:
	}

	if got := s.PageCachedRatings(ctx, viewer, []core.Title{title}, true); len(got) != 0 {
		t.Fatal("uncached detail returned provider data synchronously", got)
	}
	select {
	case <-called:
		// The request already returned while the provider remains blocked.
	case <-time.After(time.Second):
		t.Fatal("detail miss did not reach the background worker")
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for {
		got := s.PageCachedRatings(ctx, viewer, []core.Title{title}, false)[title.Key]
		if len(got) == 2 {
			if got[0].Source != "tomatoes" || got[0].Votes != 40 || got[1].Source != "popcorn" || got[1].Votes != 500 {
				t.Fatal(got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background result was not cached", got)
		}
		time.Sleep(time.Millisecond)
	}
}
