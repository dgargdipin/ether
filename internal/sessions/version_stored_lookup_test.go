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

// A stored lookup that finds no row says so distinctly, so PlaybackInfo can
// skip Resolve (which reads the same row first); every other outcome and
// Resolve's own errors are unchanged.
func TestLookupStoredVersionReportsMissingRow(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		if id == 9 {
			return nil, core.ErrNotFound
		}
		return &core.Viewer{ID: id}, nil
	}
	bus := NewEventBus(nil, active)
	defer bus.Close()
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Events: bus, Playback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 1}, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k}, nil
	}, Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
		return []core.ReleaseVariant{{ID: "one"}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	service, err := NewVersionHandles(db, b, "jellyfin", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	stored := service.(frontend.StoredVersionLookup)
	scope := frontend.VersionScope{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"}, Protocol: "jellyfin"}
	item := core.MovieKey(7)

	unknown := encodeVersionHandle(testVersionKey, "jellyfin", versionClaims{item: item, release: "never-issued", week: versionWeek(b.deps.Now())})
	_, err = stored.LookupStoredVersion(ctx, scope, unknown)
	if !errors.Is(err, frontend.ErrVersionNotStored) || !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing row: %v", err)
	}
	if _, err := service.Resolve(ctx, scope, unknown); err == nil || errors.Is(err, frontend.ErrVersionNotStored) || !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("resolve of a missing row = %v, want plain not found", err)
	}

	// Malformed ids, foreign surfaces and inactive viewers are not a
	// missing row: the caller must still run Resolve's own checks.
	for name, tc := range map[string]struct {
		scope  frontend.VersionScope
		handle string
	}{
		"malformed": {scope, "not-a-handle"},
		"surface":   {frontend.VersionScope{Viewer: scope.Viewer, Device: scope.Device, Protocol: "emby"}, unknown},
		"viewer":    {frontend.VersionScope{Viewer: &core.Viewer{ID: 9}, Device: scope.Device, Protocol: "jellyfin"}, unknown},
	} {
		if _, err := stored.LookupStoredVersion(ctx, tc.scope, tc.handle); err == nil || errors.Is(err, frontend.ErrVersionNotStored) {
			t.Fatalf("%s: %v", name, err)
		}
	}

	handle, err := service.Issue(ctx, scope, item, "one")
	if err != nil {
		t.Fatal(err)
	}
	target, err := stored.LookupStoredVersion(ctx, scope, handle)
	if err != nil || target.Item != item || target.Release != "one" {
		t.Fatalf("stored row = %+v %v", target, err)
	}
	resolved, err := service.Resolve(ctx, scope, handle)
	if err != nil || resolved != target {
		t.Fatalf("resolve = %+v %v, want %+v", resolved, err, target)
	}
}
