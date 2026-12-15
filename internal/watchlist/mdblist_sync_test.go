package watchlist

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type fakeNotConnectedErr struct{}

func (fakeNotConnectedErr) Error() string      { return "not connected" }
func (fakeNotConnectedErr) NotConnected() bool { return true }

type fakeMDBListSource struct {
	items map[int64][]core.Title
}

func (f *fakeMDBListSource) Watchlist(_ context.Context, userID int64, _ int) ([]core.Title, error) {
	ts, ok := f.items[userID]
	if !ok {
		return nil, fakeNotConnectedErr{}
	}
	return ts, nil
}

func TestSyncViewerMDBListSource(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)

	movie := core.Title{
		Key:      core.MovieKey(424242),
		Type:     core.TypeMovie,
		Title:    "MDBList Film",
		Year:     2025,
		Released: now.Add(-30 * 24 * time.Hour),
	}
	src := &fakeMDBListSource{
		items: map[int64][]core.Title{
			1: {movie},
		},
	}
	svc := New(db, Options{
		MDBList: src,
		Now:     func() time.Time { return now },
	})

	if err := svc.SaveSettings(ctx, Settings{Enabled: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}

	// Owner syncs MDBList items cleanly.
	owner := &core.User{ID: 1, IsOwner: true}
	if err := svc.Sync(ctx, owner); err != nil {
		t.Fatalf("Sync(owner) = %v", err)
	}
	items, err := svc.Items(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Title.Key != movie.Key || len(items[0].Sources) != 1 || items[0].Sources[0] != "mdblist" {
		t.Fatalf("owner items = %+v, want [%d]", items, movie.Key)
	}

	// Unlinked viewer returns NotConnected without failing sync.
	friend := &core.User{ID: 2}
	if err := svc.Sync(ctx, friend); err != nil {
		t.Fatalf("Sync(unlinked friend) = %v, want nil", err)
	}
}
