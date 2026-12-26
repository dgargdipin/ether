package episodeorder

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHomeSuccessorsUsesEffectiveGroupDuringBackfill(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := New(db, nil, cat)
	viewer := &core.User{ID: 42}
	show := core.ShowKey(10)
	episode := func(n int) core.RatingKey { return core.EpisodeKey(10, 1, n) }
	past := time.Now().AddDate(0, 0, -1)
	titles := []core.Title{{Key: show, Type: core.TypeShow, Title: "Show", Released: past}}
	for n := 1; n <= 4; n++ {
		titles = append(titles, core.Title{Key: episode(n), Type: core.TypeEpisode, ShowKey: show,
			Season: 1, Episode: n, Title: "Episode", Released: past, IDs: core.IDs{TMDB: int64(100 + n)}})
	}
	if err := cat.UpsertDetailedTitles(ctx, titles); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO episodeorder_groups(id,body,updated_at) VALUES
 ('viewer-order',?,0),('owner-order',?,0)`,
		`{"groups":[{"order":0,"episodes":[{"id":103,"season_number":1,"episode_number":30,"order":0},{"id":101,"season_number":1,"episode_number":1,"order":1},{"season_number":1,"episode_number":2,"order":2}]}]}`,
		`{"groups":[{"order":0,"episodes":[{"id":103,"season_number":1,"episode_number":3,"order":0},{"id":104,"season_number":1,"episode_number":4,"order":1}]}]}`)
	exec(`INSERT INTO episodeorder_preferences(user_id,show_key,group_id) VALUES
 (?,?,'viewer-order'),(0,?,'owner-order')`, viewer.ID, show, show)
	exec(`INSERT INTO state_watch(user_id,rating_key,view_count) VALUES (?,?,1)`, viewer.ID, episode(1))
	exec(`DELETE FROM schema_migrations WHERE component=? AND version=1`, homePositionsBackfill)

	assertSuccessors := func(wantFirst core.RatingKey) {
		t.Helper()
		anchors := map[core.RatingKey]core.RatingKey{episode(3): show, episode(2): show}
		got, err := s.HomeSuccessors(ctx, viewer, anchors)
		if err != nil {
			t.Fatal(err)
		}
		first, remainder := got[episode(3)], got[episode(2)]
		if first == nil || first.Key != wantFirst || remainder == nil || remainder.Key != episode(4) {
			t.Fatalf("got %v, want %v in the viewer's order and %v in the canonical remainder", got, wantFirst, episode(4))
		}
	}
	assertSuccessors(episode(2))
	exec(`INSERT INTO schema_migrations(component,version) VALUES (?,1)`, homePositionsBackfill)
	assertSuccessors(episode(2))
	exec(`UPDATE state_watch SET view_offset_ns=10,duration_ns=100 WHERE user_id=? AND rating_key=?`, viewer.ID, episode(1))
	assertSuccessors(episode(1))
}
