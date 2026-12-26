package experience

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestScopedRowEntriesBatchDiscoveryWithFreshPolicy(t *testing.T) {
	viewer := &core.User{ID: 7, AllowedLibraries: []core.LibraryID{2, 8}}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	entry := func(id int64) frontend.RowEntry {
		return frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Released: now}}
	}
	first, second, owned, denied, watchlist, member := entry(1), entry(2), entry(3), entry(4), entry(5), entry(6)
	future := entry(1)
	future.Title.Released = now.Add(time.Hour)
	watchlist.Watchlist = true
	watchlist.Title.Released = future.Title.Released
	member.DetailCollectionMember = true
	member.Title.Released = future.Title.Released
	child := frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &core.Title{
		Key: core.EpisodeKey(7, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(7), Released: now,
	}}
	rows := []frontend.Row{{Entries: []frontend.RowEntry{first, second, owned, denied, watchlist, member, future, child}}}
	type scopeKey struct{}
	var membershipReads int
	var batches [][]core.RatingKey
	var revoked core.RatingKey
	policy := RowEntryPolicy{Visibility: Visibility{
		PrepareTitleScope: func(ctx context.Context, _ *core.User, titles []core.Title) context.Context {
			membershipReads++
			if len(titles) != 8 {
				t.Fatalf("membership read got %d entries", len(titles))
			}
			return context.WithValue(ctx, scopeKey{}, true)
		},
		TitleScope: func(ctx context.Context, _ *core.User, title *core.Title) (context.Context, bool) {
			if ctx.Value(scopeKey{}) != true {
				t.Fatal("missing prepared library membership")
			}
			switch title.Key {
			case owned.Title.Key:
				ctx = core.WithLibraryVisibilityScope(ctx, core.Filter{CatalogueSources: []string{"arr:fixture"}})
			case denied.Title.Key:
				return ctx, false
			}
			return ctx, true
		},
		FilterAvailable: func(ctx context.Context, items []core.Title) []core.Title {
			var keys []core.RatingKey
			var kept []core.Title
			scope, scoped := core.LibraryVisibilityScope(ctx)
			for _, title := range items {
				if (title.Key == owned.Title.Key) != scoped || scoped && !slices.Equal(scope.CatalogueSources, []string{"arr:fixture"}) {
					t.Fatalf("title %v reached wrong scope: %+v", title.Key, scope)
				}
				keys = append(keys, title.Key)
				if !title.Released.After(now) && title.Key != revoked {
					kept = append(kept, title)
				}
			}
			batches = append(batches, keys)
			return kept
		},
		GetTitle: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key, Type: core.TypeShow, Adult: true}, nil
		},
	}}
	ctx := core.WithPublishedAvailability(t.Context())
	pass := policy.PrepareRows(ctx, viewer, rows)
	for i, want := range []bool{true, true, true, false, true, true, false, false} {
		if got := policy.Entry(pass, viewer, rows[0].Entries[i]); got != want {
			t.Errorf("entry %d admitted = %t, want %t", i, got, want)
		}
	}
	if membershipReads != 1 || len(batches) != 3 ||
		!slices.Equal(batches[0], []core.RatingKey{first.Title.Key, second.Title.Key, child.Title.Key}) ||
		!slices.Equal(batches[1], []core.RatingKey{owned.Title.Key}) ||
		!slices.Equal(batches[2], []core.RatingKey{future.Title.Key}) {
		t.Fatalf("membership reads = %d, discovery batches = %v", membershipReads, batches)
	}
	revoked = first.Title.Key
	pass = policy.PrepareRows(ctx, viewer, rows)
	if policy.Entry(pass, viewer, first) || !policy.Entry(pass, viewer, second) || membershipReads != 2 || len(batches) != 6 {
		t.Fatalf("next row pass failed to read current policy: reads = %d, batches = %v", membershipReads, batches)
	}
}

func TestScopedRowEntriesBoundDiscoveryBatches(t *testing.T) {
	var row frontend.Row
	for i := range scopedRowTitleBatchSize + 1 {
		row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &core.Title{
			Key: core.ShowKey(int64(i + 1)), Type: core.TypeShow,
		}})
	}
	for _, tc := range []struct {
		name   string
		grants []core.LibraryID
		want   []int
	}{
		{name: "with library grants", grants: []core.LibraryID{2}, want: []int{scopedRowTitleBatchSize, 1}},
		{name: "without library grants", want: []int{scopedRowTitleBatchSize + 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viewer := &core.User{ID: 7, AllowedLibraries: tc.grants}
			var reads []int
			policy := RowEntryPolicy{Visibility: Visibility{
				PrepareTitleScope: func(ctx context.Context, _ *core.User, _ []core.Title) context.Context { return ctx },
				FilterAvailable: func(_ context.Context, titles []core.Title) []core.Title {
					reads = append(reads, len(titles))
					return titles
				},
			}}
			ctx := policy.PrepareRows(t.Context(), viewer, []frontend.Row{row})
			for _, entry := range row.Entries {
				if !policy.Entry(ctx, viewer, entry) {
					t.Fatalf("show %v was denied", entry.Title.Key)
				}
			}
			if !slices.Equal(reads, tc.want) {
				t.Fatalf("discovery batch sizes = %v, want %v", reads, tc.want)
			}
		})
	}
}
