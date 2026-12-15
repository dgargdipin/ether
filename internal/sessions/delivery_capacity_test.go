package sessions

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/store"
)

// deliveryTestPublish reserves a token and publishes one grant, returning the
// publish error unchanged so callers can inspect it.
func deliveryTestPublish(t *testing.T, db *sql.DB, viewer, item int64, device string, at time.Time) error {
	t.Helper()
	token, err := reserveDeliveryToken(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	_, err = publishDeliveryAuthority(context.Background(), db, deliveryAuthority{ViewerID: viewer, ItemID: item, Surface: "silo", DeviceID: device,
		SessionID: "s", Generation: 1, ReleaseID: "r", Revision: "v", Token: token}, at)
	return err
}

// A viewer whose quota is full of expired grants must still publish. A
// neighbour viewer in the same shard holds the oldest expired grants, so the
// bounded retirement drains those and never reaches this viewer's rows. Before
// LiveAfterMillis, admission counted all 256 expired rows and the retirement
// was rolled back with the failed publish, so the viewer stayed saturated.
func TestDeliveryAuthorityExpiredGrantsDoNotExhaustViewer(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	t0 := time.UnixMilli(1_800_000_000_000)
	const viewer = 8
	neighbour := viewer + capability.HeaderShardCount
	for item := int64(1); item <= 32; item++ {
		if err := deliveryTestPublish(t, db, neighbour, item, "tv", t0.Add(-time.Hour)); err != nil {
			t.Fatalf("neighbour publish %d: %v", item, err)
		}
	}
	for item := int64(1); item <= 256; item++ {
		if err := deliveryTestPublish(t, db, viewer, item, "tv", t0); err != nil {
			t.Fatalf("viewer publish %d: %v", item, err)
		}
	}
	if err := deliveryTestPublish(t, db, viewer, 1000, "phone", t0.Add(3*time.Hour)); err != nil {
		t.Fatalf("publish for viewer with 256 expired grants: %v", err)
	}
	if _, ok, err := lookupDeliveryAuthority(ctx, db, viewer, 1000, "silo", "phone"); err != nil || !ok {
		t.Fatalf("new grant not stored: ok=%v err=%v", ok, err)
	}
	var left int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM capability_headers WHERE namespace=? AND viewer_id=?`, deliveryNamespace, neighbour).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("expired neighbour grants left after publish: %d, want 0 (retirement should commit)", left)
	}
}

// Live grants still bound a viewer: a publish over the live quota fails with
// the delivery domain named, and its own row is not stored.
func TestDeliveryAuthorityLiveGrantsStillBoundViewer(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	t0 := time.UnixMilli(1_800_000_000_000)
	const viewer = 8
	for item := int64(1); item <= 256; item++ {
		if err := deliveryTestPublish(t, db, viewer, item, "tv", t0); err != nil {
			t.Fatalf("viewer publish %d: %v", item, err)
		}
	}
	err := deliveryTestPublish(t, db, viewer, 1000, "phone", t0.Add(time.Hour))
	var capacity *capability.CapacityError
	if !errors.As(err, &capacity) {
		t.Fatalf("publish over live quota: err=%v, want CapacityError", err)
	}
	if !strings.Contains(err.Error(), "delivery capacity reached (viewer)") {
		t.Fatalf("error %q does not name the delivery domain", err.Error())
	}
	if _, ok, err := lookupDeliveryAuthority(ctx, db, viewer, 1000, "silo", "phone"); err != nil || ok {
		t.Fatalf("refused grant was stored: ok=%v err=%v", ok, err)
	}
}

// deliveryTestPublishSurface publishes one grant on the named surface.
func deliveryTestPublishSurface(t *testing.T, db *sql.DB, surface string, viewer, item int64, device string, at time.Time) error {
	t.Helper()
	token, err := reserveDeliveryToken(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	_, err = publishDeliveryAuthority(context.Background(), db, deliveryAuthority{ViewerID: viewer, ItemID: item, Surface: surface, DeviceID: device,
		SessionID: "s", Generation: 1, ReleaseID: "r", Revision: "v", Token: token}, at)
	return err
}

// deliveryTestExpiry returns the expiry of the stored grant's capability header.
func deliveryTestExpiry(t *testing.T, db *sql.DB, surface string, viewer, item int64, device string) time.Time {
	t.Helper()
	row, ok, err := lookupDeliveryAuthority(context.Background(), db, viewer, item, surface, device)
	if err != nil || !ok {
		t.Fatalf("grant not stored: ok=%v err=%v", ok, err)
	}
	var expires int64
	if err := db.QueryRowContext(context.Background(), `SELECT expires FROM capability_headers WHERE namespace=? AND digest=?`, deliveryNamespace, row.Digest).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	return time.UnixMilli(expires)
}

// Only WebDAV is short-lived: its grants are never read back, so they must not
// hold a two-hour quota slot. Other surfaces keep the two-hour grant.
func TestDeliveryGrantLifetimeBySurface(t *testing.T) {
	db := store.OpenTest(t)
	t0 := time.UnixMilli(1_800_000_000_000)
	for _, tc := range []struct {
		surface string
		want    time.Duration
	}{
		{"plex", 2 * time.Hour},
		{"stremio", 2 * time.Hour},
		{"webdav", 2 * time.Minute},
	} {
		if err := deliveryTestPublishSurface(t, db, tc.surface, 8, 1, "dev", t0); err != nil {
			t.Fatalf("%s publish: %v", tc.surface, err)
		}
		got := deliveryTestExpiry(t, db, tc.surface, 8, 1, "dev")
		if want := t0.Add(tc.want); !got.Equal(want) {
			t.Fatalf("%s grant expires %v, want %v (+%v)", tc.surface, got, want, tc.want)
		}
	}
}

// WebDAV grants older than their short lifetime no longer count against the
// viewer, so a new WebDAV grant is admitted. Grants still live at that moment
// keep bounding the viewer.
func TestWebDAVGrantsOlderThanLifetimeDoNotExhaustViewer(t *testing.T) {
	db := store.OpenTest(t)
	t0 := time.UnixMilli(1_800_000_000_000)
	const viewer = 1
	for item := int64(1); item <= 256; item++ {
		if err := deliveryTestPublishSurface(t, db, "webdav", viewer, item, "rclone", t0); err != nil {
			t.Fatalf("webdav publish %d: %v", item, err)
		}
	}
	if err := deliveryTestPublishSurface(t, db, "webdav", viewer, 1000, "rclone", t0.Add(time.Minute)); err == nil {
		t.Fatal("publish over live webdav quota succeeded, want capacity refusal")
	}
	if err := deliveryTestPublishSurface(t, db, "webdav", viewer, 1000, "rclone", t0.Add(3*time.Minute)); err != nil {
		t.Fatalf("webdav publish after short grants expired: %v", err)
	}
	if _, ok, err := lookupDeliveryAuthority(context.Background(), db, viewer, 1000, "webdav", "rclone"); err != nil || !ok {
		t.Fatalf("new webdav grant not stored: ok=%v err=%v", ok, err)
	}
}

// An active WebDAV stream renews its grant on the same short lifetime: the
// renewal keeps the grant live and does not extend it to two hours.
func TestWebDAVGrantRenewalKeepsShortLifetime(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	t0 := time.UnixMilli(1_800_000_000_000)
	const viewer, item, device = 1, 42, "rclone"
	if err := deliveryTestPublishSurface(t, db, "webdav", viewer, item, device, t0); err != nil {
		t.Fatal(err)
	}
	row, ok, err := lookupDeliveryAuthority(ctx, db, viewer, item, "webdav", device)
	if err != nil || !ok {
		t.Fatalf("grant not stored: ok=%v err=%v", ok, err)
	}
	renewAt := t0.Add(time.Minute)
	if err := renewDeliveryAuthority(ctx, db, row, renewAt); err != nil {
		t.Fatalf("renew active webdav grant: %v", err)
	}
	if got, want := deliveryTestExpiry(t, db, "webdav", viewer, item, device), renewAt.Add(2*time.Minute); !got.Equal(want) {
		t.Fatalf("renewed webdav grant expires %v, want %v", got, want)
	}
}
