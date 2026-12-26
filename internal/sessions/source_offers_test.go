package sessions

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSourceOffersSharedExpiryRevocationAndNoABA(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Now().UTC()
	denied := false
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		if denied {
			return nil, core.ErrUnauthorized
		}
		return &core.Viewer{ID: id}, nil
	}
	broker := &Broker{deps: BrokerDeps{SurfacePolicy: testSessionPolicy, VersionIDKey: testVersionKey, DB: db, Now: func() time.Time { return now }, ActiveViewer: active, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key}, nil
	}, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
		return []core.ReleaseVariant{{ID: "private-release"}}, nil
	}}}
	first, err := NewSourceOffers(db, broker, "silo")
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewSourceOffers(db, &Broker{deps: broker.deps}, "silo")
	if err != nil {
		t.Fatal(err)
	}
	scope := frontend.VersionScope{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"}, Protocol: "silo"}
	item := core.MovieKey(1)
	ps := &core.PlaySession{Resolution: &core.Resolution{Release: core.Release{ID: "private-release"}}}
	req := frontend.PlanRequest{Viewer: scope.Viewer, Device: scope.Device, Protocol: scope.Protocol, Item: item}
	// The new offer must also honor shorter legacy detail selectors.
	underlying := now.Add(2 * time.Minute)
	detail := seedLegacySiloDetailSource(t, db, scope, item, "private-release", "revision-one", underlying)
	target := frontend.SourceOfferTarget{Item: item, DetailSource: detail, ETag: "revision-one"}
	offer, err := first.Issue(ctx, scope, target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(offer.ID, sourceOfferTokenPrefix) || !offer.ExpiresAt.Equal(underlying.Truncate(time.Millisecond)) {
		t.Fatalf("offer %+v", offer)
	}
	got, err := second.Resolve(ctx, scope, offer.ID)
	if err != nil || got.Target != target {
		t.Fatalf("second node %+v %v", got, err)
	}
	wrong := scope
	wrong.Device.ID = "foreign"
	if _, err = second.Resolve(ctx, wrong, offer.ID); err == nil {
		t.Fatal("foreign device resolved")
	}
	wrong = scope
	wrong.Viewer = &core.Viewer{ID: 2}
	if _, err = second.Resolve(ctx, wrong, offer.ID); err == nil {
		t.Fatal("foreign viewer resolved")
	}
	wrong = scope
	wrong.Protocol = "jellyfin"
	if _, err = second.Resolve(ctx, wrong, offer.ID); err == nil {
		t.Fatal("foreign surface resolved")
	}
	if _, err = second.Resolve(ctx, scope, "2147483648"); err == nil {
		t.Fatal("legacy offer ID resolved")
	}
	denied = true
	if _, err = second.Resolve(ctx, scope, offer.ID); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatal(err)
	}
	denied = false
	if err = second.Revoke(ctx, scope, offer.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = first.Resolve(ctx, scope, offer.ID); err == nil {
		t.Fatal("revoked header resolved")
	}
	replacement, err := first.Issue(ctx, scope, target)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.ID == offer.ID {
		t.Fatal("deleted ID rebound")
	}
	// Expiration rejects handles without waiting for maintenance.
	now = now.Add(3 * time.Minute)
	if _, err = second.Resolve(ctx, scope, replacement.ID); err == nil {
		t.Fatal("expired offer resolved")
	}
	detail, err = broker.issueDetailSource(ctx, req, ps, "revision-one")
	if err != nil {
		t.Fatal(err)
	}
	target.DetailSource = detail
	replacement2, err := first.Issue(ctx, scope, target)
	if err != nil {
		t.Fatal(err)
	}
	if replacement2.ID == replacement.ID || replacement2.ID == offer.ID {
		t.Fatal("expired ID rebound")
	}
	if !replacement2.ExpiresAt.Equal(now.Add(time.Hour).Truncate(time.Millisecond)) {
		t.Fatalf("stateless detail offer expiry: %v", replacement2.ExpiresAt)
	}
	if got, err := second.Resolve(ctx, scope, replacement2.ID); err != nil || got.Target != target {
		t.Fatalf("stateless detail on second node: %+v %v", got, err)
	}
	if _, err = db.Exec(`DELETE FROM sessions_detail_sources WHERE handle=?`, detail); err != nil {
		t.Fatal(err)
	}
	if _, err = second.Resolve(ctx, scope, replacement2.ID); err != nil {
		t.Fatalf("stateless detail required a persisted selector: %v", err)
	}

}

func TestSourceOffersBatchValidatesWithoutAllocatingRows(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Now().UTC()
	b := &Broker{deps: BrokerDeps{SurfacePolicy: testSessionPolicy, VersionIDKey: testVersionKey, DB: db, Now: func() time.Time { return now }, ActiveViewer: func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key}, nil
	}, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
		return []core.ReleaseVariant{{ID: "one"}, {ID: "two"}}, nil
	}}}
	versionAPI, err := NewVersionHandles(db, b, "silo", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	scope := frontend.VersionScope{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"}, Protocol: "silo"}
	item := core.MovieKey(1)
	handles, err := versionAPI.(frontend.VersionHandleBatch).IssueBatch(ctx, scope, item, []string{"one", "two"})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewSourceOffers(db, b, "silo")
	if err != nil {
		t.Fatal(err)
	}
	targets := []frontend.SourceOfferTarget{{Item: item, VersionHandle: handles["one"]}, {Item: item, VersionHandle: handles["two"]}}
	if _, err = service.IssueBatch(ctx, scope, append(targets, frontend.SourceOfferTarget{Item: item})); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("invalid batch: %v", err)
	}
	batch, err := service.IssueBatch(ctx, scope, append(targets, targets[0]))
	if err != nil || len(batch) != 3 || batch[0].ID != batch[2].ID || batch[0].ID == batch[1].ID {
		t.Fatalf("batch: %+v %v", batch, err)
	}
	var count int
	if err = db.QueryRow(`SELECT COUNT(*) FROM sessions_source_offers`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("persisted payload %d %v", count, err)
	}
	if err = db.QueryRow(`SELECT COUNT(*) FROM capability_headers WHERE namespace=?`, sourceOfferNamespace).Scan(&count); err != nil || count != 0 {
		t.Fatalf("persisted header %d %v", count, err)
	}

	// Numeric-only clients keep the original wire format and can resolve
	// the offer through the same playback entry point.
	legacy, err := service.Issue(frontend.WithLegacySourceOffers(ctx), scope, targets[0])
	if err != nil {
		t.Fatal(err)
	}
	if n, err := strconv.ParseInt(legacy.ID, 10, 32); err != nil || n <= 0 || strconv.FormatInt(n, 10) != legacy.ID {
		t.Fatalf("invalid legacy file ID %q", legacy.ID)
	}
	if got, err := service.Resolve(ctx, scope, legacy.ID); err != nil || got.Target != targets[0] {
		t.Fatalf("legacy offer resolution: %+v %v", got, err)
	}
}

func seedLegacySiloDetailSource(t *testing.T, db *sql.DB, scope frontend.VersionScope, item core.RatingKey, release, revision string, expiry time.Time) string {
	t.Helper()
	handle, err := randomUUID()
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO sessions_detail_sources(handle,viewer_id,surface,device_id,item_id,release_id,revision,expires) VALUES(?,?,?,?,?,?,?,?)`,
		handle, scope.Viewer.ID, string(scope.Protocol), scope.Device.ID, int64(item), release, revision, expiry.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	return handle
}
