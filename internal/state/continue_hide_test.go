package state

import (
	"maps"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestContinueHiddenUsesLiveViewerIdentities(t *testing.T) {
	s, now := newTestState(t)
	ctx := reqmemo.With(t.Context())
	show, _ := core.AllocatedKey(core.KindShow, 1)
	episode, _ := core.AllocatedKey(core.KindEpisode, 1)
	unknown, _ := core.AllocatedKey(core.KindSeason, 1)
	packedShow := core.ShowKey(9)
	packedEpisode := core.EpisodeKey(9, 1, 1)
	movie, _ := core.AllocatedKey(core.KindMovie, 1)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO catalog_allocated_child
		(key,show_key,parent_key,kind,season,episode) VALUES(?,?,?,?,1,1)`,
		episode, show, show, int(episode.Kind())); err != nil {
		t.Fatal(err)
	}
	// Legacy removals have no timestamp. Unresolved allocated children retain
	// their original key, even when other children in the batch resolve.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO state_continue_hidden(user_id,item_key)
		VALUES(1,?),(1,?),(2,?)`, unknown, packedShow, movie); err != nil {
		t.Fatal(err)
	}
	check := func(uid int64, keys []core.RatingKey, queries int64, want map[core.RatingKey]bool) {
		t.Helper()
		readCtx, stats := store.WithQueryStats(ctx)
		got, err := s.ContinueHidden(readCtx, uid, keys)
		if err != nil || !maps.Equal(got, want) || stats.Queries() != queries || stats.Writes() != 0 {
			t.Fatalf("viewer %d: hidden=%v want=%v statements=%v err=%v", uid, got, want, stats.Statements(), err)
		}
	}
	check(1, nil, 0, nil)
	canonical := []core.RatingKey{show, movie, packedEpisode, show}
	check(1, canonical, 1, map[core.RatingKey]bool{packedShow: true})
	if err := s.HideContinueAccount(ctx, 1, episode); err != nil {
		t.Fatal(err)
	}
	check(1, canonical, 1, map[core.RatingKey]bool{show: true, packedShow: true})
	children := append([]core.RatingKey{unknown, packedEpisode}, slices.Repeat([]core.RatingKey{episode}, 400)...)
	check(1, children, 2, map[core.RatingKey]bool{show: true, packedShow: true, unknown: true})
	check(2, canonical, 1, map[core.RatingKey]bool{movie: true})
	if at, hidden, err := s.ContinueHiddenAt(ctx, 1, episode); err != nil || !hidden || !at.Equal(*now) {
		t.Fatalf("allocated episode dismissal: at=%v hidden=%v err=%v", at, hidden, err)
	}
	if at, hidden, err := s.ContinueHiddenAt(ctx, 1, packedEpisode); err != nil || !hidden || !at.IsZero() {
		t.Fatalf("legacy dismissal: at=%v hidden=%v err=%v", at, hidden, err)
	}
	if err := s.RestoreContinue(ctx, 1, episode); err != nil {
		t.Fatal(err)
	}
	check(1, children, 2, map[core.RatingKey]bool{packedShow: true, unknown: true})
}

func TestContinueHiddenSQLiteViewerWithoutDismissalsSkipsCandidateProbes(t *testing.T) {
	s, _ := newTestState(t)
	if store.DialectOf(s.db) != store.SQLite {
		t.Skip("SQLite instruction counts")
	}
	ctx := t.Context()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO state_continue_hidden(user_id,item_key) VALUES(2,?)`, core.MovieKey(1)); err != nil {
		t.Fatal(err)
	}
	keys := make([]core.RatingKey, 300)
	for i := range keys {
		keys[i] = core.MovieKey(int64(i + 1))
	}
	steps := func(keys []core.RatingKey) int64 {
		t.Helper()
		readCtx, stats := store.WithQueryStats(ctx)
		got, err := s.ContinueHidden(readCtx, 1, keys)
		stmts := stats.Statements()
		if err != nil || len(got) != 0 || len(stmts) != 1 {
			t.Fatalf("hidden=%v statements=%v err=%v", got, stmts, err)
		}
		_, arg := store.IntegerKeyRows(store.SQLite, keys)
		n, err := store.SQLiteStatementSteps(ctx, s.db, stmts[0].SQL, []any{int64(1), arg})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if small, large := steps(keys[:1]), steps(keys); small != large {
		t.Fatalf("SQLite work grew for a viewer with no dismissals: %d to %d steps", small, large)
	}
}
