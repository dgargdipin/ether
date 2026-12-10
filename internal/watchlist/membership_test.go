package watchlist

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestMembershipSelectsLatestCurrentSourceAndUnknownTime(t *testing.T) {
	s, _, _, _, _, now := setup(t)
	ctx := context.Background()
	key := core.MovieKey(1)
	if present, at, err := s.Membership(ctx, 1, key); err != nil || present || at != nil {
		t.Fatal(present, at, err)
	}
	title := core.Title{Key: key, Title: "Test", Type: core.TypeMovie}
	if err := s.upsert(ctx, 1, "first", title); err != nil {
		t.Fatal(err)
	}
	first := *now
	*now = now.Add(time.Hour)
	if err := s.upsert(ctx, 1, "second", title); err != nil {
		t.Fatal(err)
	}
	if err := s.upsert(ctx, 1, "first", title); err != nil {
		t.Fatal(err)
	}
	p, at, err := s.Membership(ctx, 1, key)
	if err != nil || !p || at == nil || !at.Equal(*now) {
		t.Fatal(p, at, err)
	}
	if p, ts, e := s.Membership(ctx, 2, key); e != nil || p || ts != nil {
		t.Fatal("viewer isolation", p, ts, e)
	}
	if _, err = s.db.ExecContext(ctx, `DELETE FROM watchlist_items WHERE user_id=? AND item_key=? AND source=?`, 1, key, "second"); err != nil {
		t.Fatal(err)
	}
	p, at, err = s.Membership(ctx, 1, key)
	if err != nil || !p || at == nil || !at.Equal(first) {
		t.Fatal("source removal", p, at, err)
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE watchlist_items SET added=0 WHERE user_id=? AND item_key=?`, 1, key); err != nil {
		t.Fatal(err)
	}
	if p, ts, e := s.Membership(ctx, 1, key); e != nil || !p || ts != nil {
		t.Fatal("unknown timestamp", p, ts, e)
	}
}

func TestOrderedKeysDedupesSourcesNewestFirstAndIsolatesViewer(t *testing.T) {
	s, _, _, _, _, now := setup(t)
	ctx := context.Background()
	old := core.Title{Key: core.MovieKey(11), Title: "Old", Type: core.TypeMovie}
	newer := core.Title{Key: core.MovieKey(12), Title: "New", Type: core.TypeMovie}
	if err := s.upsert(ctx, 1, "manual", old); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Hour)
	if err := s.upsert(ctx, 1, "trakt", newer); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Hour)
	if err := s.upsert(ctx, 1, "trakt", old); err != nil { // second source, newest overall
		t.Fatal(err)
	}
	keys, err := s.OrderedKeys(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0] != old.Key || keys[1] != newer.Key {
		t.Fatalf("keys=%v", keys)
	}
	keys, err = s.OrderedKeys(ctx, 2)
	if err != nil || len(keys) != 0 {
		t.Fatalf("viewer isolation keys=%v err=%v", keys, err)
	}
}
