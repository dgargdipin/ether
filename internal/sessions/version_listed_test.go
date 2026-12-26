package sessions

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// A list row names a configured slot without a write. It resolves to the
// same offered release as detail, with the parent supplied to playback.
func TestListedVersionHandleResolvesAtPlayLikeIssued(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	var clock atomic.Int64
	clock.Store(time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC).Unix())
	now := func() time.Time { return time.Unix(clock.Load(), 0) }
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	bus := NewEventBus(nil, active)
	defer bus.Close()
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Now: now, Events: bus, Playback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 1}, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k}, nil
	}, Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
		return []core.ReleaseVariant{{ID: "vs:auto", Auto: true}, {ID: "vs:alt"}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	service, err := NewVersionHandles(db, b, "jellyfin", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	listed := service.(frontend.ListedVersionHandles)
	scope := frontend.VersionScope{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"}, Protocol: "jellyfin"}
	item := core.MovieKey(7)
	id := listed.ListedHandle(scope, item, "vs:alt")
	var count int
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_version_ids`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("listing wrote %d rows: %v", count, err)
	}
	if _, err = service.Resolve(ctx, scope, id); err == nil {
		t.Fatal("an unrecorded listed id resolved without its parent")
	}
	target, err := listed.ResolveListed(ctx, scope, item, id)
	if err != nil || target.Item != item || target.Release != "vs:alt" {
		t.Fatalf("listed resolve: %+v %v", target, err)
	}
	issued, err := service.Issue(ctx, scope, item, "vs:alt")
	if err != nil || issued == id {
		t.Fatalf("issued %q, listed %q: %v", issued, id, err)
	}
	if got, err := service.Resolve(ctx, scope, issued); err != nil || got != target {
		t.Fatalf("issued id: %+v %v, want %+v", got, err, target)
	}
	if _, err := service.Resolve(ctx, scope, id); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("issuing the same selector enabled parentless listed lookup: %v", err)
	}
	if _, err = listed.ResolveListed(ctx, scope, core.MovieKey(8), id); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("listed id resolved for another item: %v", err)
	}
	if _, err = listed.ResolveListed(ctx, scope, item, listed.ListedHandle(scope, item, "vs:gone")); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unoffered listed id: %v", err)
	}

	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_version_revocations`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("version issuance or resolution wrote %d revocations: %v", count, err)
	}

	velaScope := scope
	velaScope.Protocol = "vela"
	vela, err := NewVersionHandles(db, b, velaScope.Protocol, testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	velaListed := vela.(frontend.ListedVersionHandles)
	velaID := velaListed.ListedHandle(velaScope, item, "vs:alt")
	if _, err := vela.Resolve(ctx, velaScope, velaID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("parentless long listed ID resolved: %v", err)
	}
	if got, err := velaListed.ResolveListed(ctx, velaScope, item, velaID); err != nil || got != target {
		t.Fatalf("long listed ID: %+v %v, want %+v", got, err, target)
	}

	issuedWeek := versionWeek(now())
	clock.Store((versionClaims{week: issuedWeek}).expires().Unix())
	if _, err = service.Resolve(ctx, scope, issued); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expired issued ID resolved: %v", err)
	}
	if _, err = listed.ResolveListed(ctx, scope, item, id); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expired listed ID resolved: %v", err)
	}
	if _, err = velaListed.ResolveListed(ctx, velaScope, item, velaID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expired long listed ID resolved: %v", err)
	}
	clock.Store((issuedWeek + 16) * versionWeekSeconds)
	if _, err = listed.ResolveListed(ctx, scope, item, id); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expired listed ID resolved after its encoded week wrapped: %v", err)
	}

	legacy := legacyVersionID(testVersionKey, scope.Protocol, item, "vs:alt")
	if _, err := db.ExecContext(ctx, `INSERT INTO sessions_version_ids(handle,surface,item_id,release_id,seen_at) VALUES(?,?,?,?,?)`,
		legacy, string(scope.Protocol), item, "vs:alt", now().Unix()); err != nil {
		t.Fatal(err)
	}
	if got, err := service.Resolve(ctx, scope, legacy); err != nil || got != target {
		t.Fatalf("legacy ID: %+v %v, want %+v", got, err, target)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM sessions_version_ids WHERE handle=?`, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Resolve(ctx, scope, legacy); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted legacy ID resolved: %v", err)
	}
}
