package ratings

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPosterDemandUsesPageSnapshotAndProviderSources(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	s := New(db, Options{Now: func() time.Time { return now }})
	cfg := Settings{Enabled: true, Provider: "mdblist", APIKey: "synthetic", CacheHours: 24, Critic: "tomatoes"}
	if err := s.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{TMDB: 1}, VoteCount: 50, Rating: 7}
	snapshot := func() bool {
		return s.NeedsPosterLookup(s.WithPage(ctx, []core.Title{title}), &title, nil)
	}
	page := s.WithPage(ctx, []core.Title{title})
	if !snapshot() || !s.NeedsPosterLookup(page, &title, []string{"letterboxd"}) {
		t.Fatal("a missing selected score did not qualify")
	}
	if s.NeedsPosterLookup(ctx, &title, nil) || s.NeedsPosterLookup(page, &title, []string{"tmdb", "plugin.score"}) {
		t.Fatal("unsnapshotted, catalogue or plugin score requested a provider lookup")
	}
	source := sourceOf(&title)
	if _, err := s.writeCache(ctx, title.Key, cacheProvider(cfg), cacheRow{}, cacheEntry{Source: &source, Badges: []Badge{}}, now.Unix()); err != nil {
		t.Fatal(err)
	}
	if snapshot() {
		t.Fatal("fresh empty provider response was treated as missing")
	}
	now = now.Add(25 * time.Hour)
	if !snapshot() {
		t.Fatal("expired provider response did not qualify")
	}
}

func TestVisiblePosterQueueLeavesRoomForDetail(t *testing.T) {
	s := New(nil, Options{})
	for id := 1; id <= visibleQueueLimit; id++ {
		title := core.Title{Key: core.MovieKey(int64(id)), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0000001"}}
		if !s.QueueVisible(title) {
			t.Fatalf("demand %d was not queued", id)
		}
		different := title
		different.IDs.IMDB = "tt0000002"
		if s.QueueVisible(different) || s.queued[title.Key].IDs.IMDB != title.IDs.IMDB {
			t.Fatal("visible demand replaced an already queued title")
		}
	}
	title := core.Title{Key: core.MovieKey(100), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0000100"}}
	if s.QueueVisible(title) {
		t.Fatal("visible demand exceeded its queue limit")
	}
	s.Queue(title)
	if len(s.queued) != visibleQueueLimit+1 {
		t.Fatal("visible demand consumed the slot for a direct title request")
	}
}
