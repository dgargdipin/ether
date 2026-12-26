package experience

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestReportedRowBatchesVisibilityAndRechecksCurrentPolicy(t *testing.T) {
	db := store.OpenTest(t)
	first, second := core.ShowKey(10), core.ShowKey(20)
	var availabilityCalls, recorded int
	revoke := false
	visibility := Visibility{
		Policy: allowAllPolicy{},
		TitleScope: func(ctx context.Context, _ *core.User, _ *core.Title) (context.Context, bool) {
			return ctx, true
		},
		FilterAvailable: func(_ context.Context, titles []core.Title) []core.Title {
			availabilityCalls++
			if len(titles) != 2 {
				t.Errorf("availability input = %v, want both row titles", titles)
			}
			if revoke {
				return titles[:1]
			}
			return titles
		},
	}
	policy := RowInteractionPolicy{
		Libraries: []Library{{ID: 2, Type: core.TypeShow}},
		AllowEntry: func(context.Context, *core.User, string, string) bool {
			t.Error("report used a scalar title policy check")
			return false
		},
		AllowTitles: func(ctx context.Context, u *core.User, keys []core.RatingKey) map[core.RatingKey]bool {
			titles := make([]core.Title, 0, len(keys))
			for _, key := range keys {
				titles = append(titles, core.Title{Key: key, Type: core.TypeShow})
			}
			allowed := FavoriteVisibleTitleKeys(ctx, u, titles, visibility)
			for _, key := range keys {
				if _, checked := allowed[key]; !checked {
					allowed[key] = false
				}
			}
			return allowed
		},
	}
	receipts, err := NewReceipts(ReceiptOptions{
		DB: db, TTL: time.Minute, MaxPerDevice: 10,
		Active: func(_ context.Context, id int64) (*core.User, error) {
			return &core.User{ID: id, IsOwner: true}, nil
		},
		Allowed: func(ctx context.Context, u *core.User, _ core.Device, _ core.Protocol, subject ReceiptSubject) bool {
			return policy.Allowed(ctx, u, subject)
		},
		AllowedAction: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) bool {
			return true
		},
		PrepareBatch: policy.PrepareBatch,
		Record: func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) error {
			recorded++
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 1, IsOwner: true}
	dev := core.Device{ID: "tv"}
	handle, err := receipts.Issue(t.Context(), viewer, dev, "emby", ReceiptSubject{
		Kind: "row", ID: "recent", Impression: &core.NeutralImpression{
			RowID: "recent", Kind: "recent", Placement: string(frontend.PlacementLibrary), ViewID: "2",
			Entries: []core.NeutralEntryRef{
				{Kind: string(frontend.RowEntryTitle), ID: first.String()},
				{Kind: string(frontend.RowEntryTitle), ID: second.String()},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	interaction := frontend.RowInteraction{Viewer: viewer, Device: dev, Protocol: "emby", Handle: handle, Kind: frontend.RowImpression}
	if err := receipts.Report(t.Context(), interaction); err != nil {
		t.Fatal(err)
	}
	revoke = true
	interaction.Kind = frontend.RowPlay
	if err := receipts.Report(t.Context(), interaction); !errors.Is(err, ErrReceipt) {
		t.Fatalf("report after a title was revoked = %v, want ErrReceipt", err)
	}
	if recorded != 1 || availabilityCalls != 3 {
		t.Fatalf("recorded %d interactions in %d availability calls, want 1 in 3", recorded, availabilityCalls)
	}
}

type receiptEvidenceKey struct{}
type receiptViewKey struct{}

type receiptEvidencePolicy struct {
	allowAllPolicy
	loads int
}

func (p *receiptEvidencePolicy) PrepareVisibilityEvidence(ctx context.Context, _ *core.User, titles []core.Title) context.Context {
	p.loads++
	covered := make(map[core.RatingKey]bool, len(titles))
	for _, title := range titles {
		covered[title.Key] = true
	}
	return context.WithValue(ctx, receiptEvidenceKey{}, covered)
}

func TestRowReceiptsShareFavoriteEvidenceAcrossViews(t *testing.T) {
	viewer := &core.User{ID: 2, AllowedLibraries: []core.LibraryID{1, 2}}
	movie, episode := core.MovieKey(1), core.EpisodeKey(2, 1, 1)
	evidence := &receiptEvidencePolicy{}
	policy := RowInteractionPolicy{
		Visibility: Visibility{Policy: evidence},
		GetScopeTitles: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			titles := make(map[core.RatingKey]core.Title, len(keys))
			for _, key := range keys {
				titles[key] = core.Title{Key: key}
			}
			return titles, nil
		},
		ScopeLibrary: func(ctx context.Context, _ *core.User, view string) context.Context {
			return context.WithValue(ctx, receiptViewKey{}, view)
		},
		AllowTitles: func(ctx context.Context, _ *core.User, keys []core.RatingKey) map[core.RatingKey]bool {
			covered, _ := ctx.Value(receiptEvidenceKey{}).(map[core.RatingKey]bool)
			if len(covered) != 2 || !covered[movie] || !covered[episode] {
				t.Fatalf("view did not get title evidence for the whole page: %v", covered)
			}
			return map[core.RatingKey]bool{keys[0]: ctx.Value(receiptViewKey{}) == "1"}
		},
	}
	subject := func(view string, key core.RatingKey) ReceiptSubject {
		return ReceiptSubject{Impression: &core.NeutralImpression{
			Placement: string(frontend.PlacementLibrary), ViewID: view,
			Entries: []core.NeutralEntryRef{{Kind: string(frontend.RowEntryTitle), ID: key.String()}},
		}}
	}
	ctx := policy.PrepareBatch(t.Context(), viewer, []ReceiptSubject{subject("1", movie), subject("2", episode)})
	prefetch, _ := ctx.Value(rowInteractionPrefetchKey{}).(rowInteractionPrefetch)
	if evidence.loads > 1 || !prefetch.entryTitles["1"][movie] || prefetch.entryTitles["2"][episode] {
		t.Fatalf("evidence loads %d, per-view decisions %v", evidence.loads, prefetch.entryTitles)
	}
}
