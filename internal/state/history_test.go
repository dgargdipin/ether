package state

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestHistoryPersistentIdentityAndKinds(t *testing.T) {
	s, now := newTestState(t)
	ctx := WithOrigin(context.Background(), Origin{DeviceID: 1 << 40})
	key := core.MovieKey(1)
	if err := s.Scrobble(ctx, 1, key); err != nil {
		t.Fatal(err)
	}
	first, err := s.QueryHistory(ctx, core.HistoryQuery{UserID: 1, ViewType: 1, Limit: 20})
	if err != nil || len(first) != 1 {
		t.Fatalf("%+v %v", first, err)
	}
	if first[0].ID == 0 || first[0].DeviceID != 1<<40 {
		t.Fatalf("identity lost: %+v", first[0])
	}
	if err := s.DeleteHistory(ctx, 2, first[0].ID); err == nil {
		t.Fatal("cross-viewer delete accepted")
	}
	if err := s.DeleteHistory(ctx, 1, first[0].ID); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Millisecond)
	if err := s.Scrobble(ctx, 1, key); err != nil {
		t.Fatal(err)
	}
	newer, _ := s.QueryHistory(ctx, core.HistoryQuery{UserID: 1, ViewType: 1, Limit: 20})
	if len(newer) != 1 || newer[0].ID <= first[0].ID {
		t.Fatalf("ID reused: %+v", newer)
	}
	empty, _ := s.QueryHistory(ctx, core.HistoryQuery{UserID: 1, ViewType: 0, Limit: 20})
	if len(empty) != 0 {
		t.Fatal("manual scrobble became playback history")
	}
	// Same-second order is the stable primary-key order for either direction.
	if err := s.Scrobble(ctx, 1, key); err != nil {
		t.Fatal(err)
	}
	for _, asc := range []bool{false, true} {
		rows, err := s.QueryHistory(ctx, core.HistoryQuery{UserID: 1, ViewType: 1, Asc: asc, Limit: 20})
		if err != nil || len(rows) != 2 || rows[0].ID >= rows[1].ID {
			t.Fatalf("tie order %+v %v", rows, err)
		}
	}
	sec := now.Unix()
	rows, err := s.QueryHistory(ctx, core.HistoryQuery{UserID: 1, ViewType: 1, Since: &sec, Until: &sec, At: &sec, Limit: 20})
	if err != nil || len(rows) != 2 {
		t.Fatalf("inclusive seconds %+v %v", rows, err)
	}
}

func TestCompletedHistoryAllocatedAncestryAndUnlimitedWindow(t *testing.T) {
	s, now := newTestState(t)
	ctx := t.Context()
	episode, _ := core.AllocatedKey(core.KindEpisode, 1)
	season, _ := core.AllocatedKey(core.KindSeason, 1)
	show, _ := core.AllocatedKey(core.KindShow, 1)
	for _, key := range []core.RatingKey{episode, season} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO catalog_allocated_child
			(key,show_key,parent_key,kind,season,episode) VALUES(?,?,?,?,1,0)`,
			key, show, show, int(key.Kind())); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []core.RatingKey{episode, season, show, core.EpisodeKey(1, 1, 1), core.MovieKey(1)} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO state_history(user_id,rating_key,viewed_at,completed)
			VALUES(1,?,?,1)`, key, now.UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	from, to := now.Add(-time.Hour), now.Add(time.Hour)
	movies, shows, err := s.CompletedCounts(ctx, 1, from, to)
	if err != nil || movies != 1 || shows != 2 {
		t.Fatalf("movies=%d shows=%d err=%v", movies, shows, err)
	}
	entries, err := s.CompletedBetween(ctx, 1, from, to, []core.KeyKind{core.KindEpisode}, 1, 0)
	if err != nil || len(entries) != 1 || entries[0].Key != episode {
		t.Fatalf("episodes after offset: %+v, err=%v", entries, err)
	}
}
