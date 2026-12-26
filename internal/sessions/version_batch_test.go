package sessions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVersionHandleBatchValidatesOnceAndIsAtomic(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	bus := NewEventBus(nil, active)
	defer bus.Close()
	lookups, variants := 0, 0
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Events: bus, Playback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 1}, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		lookups++
		return &core.Title{Key: k}, nil
	}, Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
		variants++
		return []core.ReleaseVariant{{ID: "one"}, {ID: "two"}, {ID: "three"}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	service, err := NewVersionHandles(db, b, "jellyfin", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	batch, ok := service.(frontend.VersionHandleBatch)
	if !ok {
		t.Fatal("batch capability missing")
	}
	scope := frontend.VersionScope{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"}, Protocol: "jellyfin"}
	item := core.MovieKey(7)
	if _, err = batch.IssueBatch(ctx, scope, item, []string{"one", "missing"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("invalid batch: %v", err)
	}
	var count int
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_version_ids`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial batch: %d %v", count, err)
	}
	lookups, variants = 0, 0
	got, err := batch.IssueBatch(ctx, scope, item, []string{"two", "one", "one"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["one"] == "" || got["two"] == "" || got["one"] == got["two"] || lookups != 1 || variants != 1 {
		t.Fatalf("batch=%v lookups=%d variants=%d", got, lookups, variants)
	}
	again, err := batch.IssueBatch(ctx, scope, item, []string{"one", "two"})
	if err != nil || got["one"] != again["one"] || got["two"] != again["two"] {
		t.Fatalf("unstable batch: %v %v", again, err)
	}
	if _, err = batch.IssueBatch(ctx, scope, item, make([]string, 129)); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("unbounded batch: %v", err)
	}
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_version_ids`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("stateless issuance created %d legacy rows: %v", count, err)
	}

	available := service.(frontend.AvailableVersionHandleBatch)
	lookups, variants = 0, 0
	got, err = available.IssueAvailable(ctx, scope, item, []string{"one", "missing", "three", "one"})
	if err != nil || len(got) != 2 || got["one"] != again["one"] || got["three"] == "" || lookups != 1 || variants != 1 {
		t.Fatalf("available=%v err=%v lookups=%d variants=%d", got, err, lookups, variants)
	}
	got, err = available.IssueAvailable(ctx, scope, item, []string{"missing"})
	if err != nil || len(got) != 0 {
		t.Fatalf("unavailable=%v err=%v", got, err)
	}
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_version_ids`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("stateless IssueAvailable created %d legacy rows: %v", count, err)
	}
}
