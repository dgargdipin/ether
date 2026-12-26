package state

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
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
	// A repeat at the same timestamp collapses into one title. A later
	// completion on the exclusive upper bound cannot shadow it.
	for _, at := range []time.Time{*now, to} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO state_history(user_id,rating_key,viewed_at,completed)
			VALUES(1,?,?,1)`, episode, at.UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	movies, shows, err := s.CompletedCounts(ctx, 1, from, to)
	if err != nil || movies != 1 || shows != 2 {
		t.Fatalf("movies=%d shows=%d err=%v", movies, shows, err)
	}
	entries, err := s.CompletedBetween(ctx, 1, from, to, []core.KeyKind{core.KindEpisode}, 1, 0)
	if err != nil || len(entries) != 1 || entries[0].Key != episode || !entries[0].ViewedAt.Equal(*now) {
		t.Fatalf("episodes after offset: %+v, err=%v", entries, err)
	}
}

func TestCompletedHistoryPagesBusyWindow(t *testing.T) {
	db := store.OpenTest(t)
	s := New(db, Options{})
	ctx := t.Context()
	from := time.Date(2026, time.January, 1, 5, 0, 0, 0, time.UTC)
	to := from.AddDate(1, 0, 0)
	tied := from.Add(time.Hour)
	latest := to.Add(-2 * time.Nanosecond)
	const pageSize, moviesInTie = 512, 515

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	insert := func(viewer int64, key core.RatingKey, at time.Time, completed int) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, `INSERT INTO state_history(user_id,rating_key,viewed_at,completed)
			VALUES(?,?,?,?)`, viewer, key, at.UnixNano(), completed); err != nil {
			t.Fatal(err)
		}
	}
	// Insert in reverse key order to make a timestamp tie cross the page boundary.
	for id := moviesInTie; id >= 1; id-- {
		insert(1, core.MovieKey(int64(id)), tied, 1)
	}
	firstKey := core.MovieKey(moviesInTie)
	lowerBoundKey := core.MovieKey(moviesInTie + 1)
	insert(1, firstKey, latest, 1)
	insert(1, firstKey, to, 1)
	insert(1, firstKey, to.Add(-time.Nanosecond), 0)
	insert(2, firstKey, to.Add(-time.Nanosecond), 1)
	insert(1, core.MovieKey(pageSize), tied, 1)
	insert(1, lowerBoundKey, from, 1)
	insert(1, core.MovieKey(moviesInTie+2), from.Add(-time.Nanosecond), 1)
	insert(1, core.MovieKey(moviesInTie+3), to, 1)
	insert(1, core.EpisodeKey(1, 1, 1), latest, 1)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	checkEntry := func(entry core.HistoryEntry, key core.RatingKey, at time.Time) {
		t.Helper()
		if entry.UserID != 1 || !entry.Completed || entry.Key != key || !entry.ViewedAt.Equal(at) {
			t.Fatalf("entry %+v, want viewer 1 completion of %d at %v", entry, key, at)
		}
	}
	kinds := []core.KeyKind{core.KindMovie}
	page, err := s.CompletedBetween(ctx, 1, from, to, kinds, 0, pageSize)
	if err != nil || len(page) != pageSize {
		t.Fatalf("first page has %d entries, err=%v", len(page), err)
	}
	checkEntry(page[0], firstKey, latest)
	for i, entry := range page[1:] {
		checkEntry(entry, core.MovieKey(int64(i+1)), tied)
	}
	remaining, err := s.CompletedBetween(ctx, 1, from, to, kinds, pageSize, pageSize)
	if err != nil || len(remaining) != 4 {
		t.Fatalf("second page has %d entries, err=%v", len(remaining), err)
	}
	for i, entry := range remaining[:3] {
		checkEntry(entry, core.MovieKey(int64(pageSize+i)), tied)
	}
	checkEntry(remaining[3], lowerBoundKey, from)
	if movies, shows, err := s.CompletedCounts(ctx, 1, from, to); err != nil || movies != moviesInTie+1 || shows != 1 {
		t.Fatalf("movies=%d shows=%d err=%v", movies, shows, err)
	}
}
