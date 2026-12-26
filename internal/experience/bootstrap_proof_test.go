package experience

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// Proof reuse is legal only for the epoch the outer bootstrap will check.
// A changed epoch must not stamp old, memoized policy onto new receipts.
func TestBootstrapProofReuseAndReceiptEpochFence(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	epoch, err := viewerpolicy.Read(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	ctx = WithBootstrapProof(ctx, 7, epoch)
	reads := 0
	active := func(context.Context, int64) (*core.User, error) { reads++; return &core.User{ID: 7}, nil }
	for range 3 {
		if _, err := bootstrapActive(ctx, active, 7); err != nil {
			t.Fatal(err)
		}
	}
	if reads != 1 {
		t.Fatalf("active reads=%d", reads)
	}
	now := time.Unix(1700000000, 0)
	opts := relayOptions(db, &now, 100, true, nil)
	receipts, err := NewReceipts(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err = viewerpolicy.Bump(ctx, db); err != nil {
		t.Fatal(err)
	}
	tokens, err := receipts.IssueBatch(ctx, &core.User{ID: 7}, core.Device{ID: "tv"}, "vela", []ReceiptSubject{{Kind: "title", ID: "one"}})
	if !errors.Is(err, viewerpolicy.ErrChanged) || tokens != nil {
		t.Fatalf("stale proof issued tokens=%v err=%v", tokens, err)
	}
	var count int
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM experience_receipts`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("receipts=%d err=%v", count, err)
	}
}

func TestBootstrapProofReplacesManifestAfterMembershipChanges(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Now()
	opts := relayOptions(db, &now, 100, true, nil)
	opts.VelaRowKey = make([]byte, 32)
	receipts, err := NewReceipts(opts)
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 7, IsOwner: true}
	var watch uint64
	builds := 0
	service, err := NewRuntimeRowViews(RuntimeRowViews{
		DB: db, Protocol: "vela", Receipts: receipts,
		Active:       func(context.Context, int64) (*core.User, error) { return viewer, nil },
		PendingWatch: func(int64) uint64 { return watch },
		ListingRevision: func(context.Context, *core.User, time.Time) (string, error) {
			return "same-ranking-and-offers", nil
		},
		CachedGetMany: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			titles := make(map[core.RatingKey]core.Title, len(keys))
			for _, key := range keys {
				titles[key] = core.Title{Key: key, Type: core.TypeMovie, Title: "Film"}
			}
			return titles, nil
		},
		Situation: func(frontend.RowRequest) core.HomeSituation { return core.HomeSituation{Now: now} },
		Snapshot: func(context.Context, frontend.RowRequest, core.HomeSituation) ([]frontend.Row, error) {
			builds++
			title := core.Title{Key: core.MovieKey(int64(watch + 1)), Type: core.TypeMovie, Title: "Film"}
			return []frontend.Row{{ID: "continue", Kind: "continue", Title: "Continue Watching", Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &title}}}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	list := frontend.RowViewRequest{Viewer: viewer, Device: core.Device{ID: "tv"}, Protocol: "vela", Placement: frontend.PlacementHome}
	first, err := service.ListRowViews(ctx, list)
	if err != nil || len(first) != 1 {
		t.Fatalf("initial listing = %v, %v", first, err)
	}
	watch++
	for range 2 {
		views, err := service.ListRowViews(WithBootstrapProof(ctx, viewer.ID, 0), list)
		if err != nil || len(views) != 1 || views[0].ID == first[0].ID || builds != 2 {
			t.Fatalf("current listing = %v, %v, builds = %d", views, err, builds)
		}
		page := frontend.RowViewPageRequest{Viewer: viewer, Device: list.Device, Protocol: list.Protocol, ID: views[0].ID, Limit: 1}
		if err := service.ValidateRowViews(ctx, []frontend.RowViewPageRequest{page}); err != nil {
			t.Fatalf("replacement row is invalid: %v", err)
		}
		page.ID = first[0].ID
		if err := service.ValidateRowViews(ctx, []frontend.RowViewPageRequest{page}); !errors.Is(err, ErrRowViewStale) {
			t.Fatalf("old row validation = %v, want stale", err)
		}
	}
}
