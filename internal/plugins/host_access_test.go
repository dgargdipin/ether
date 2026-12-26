package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHostAccessCacheInvalidatesOnWrites(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	rec := env.installHello(t, "1.0.0")
	h := &host{m: env.m, plugin: rec.ID}
	reads, stats := store.WithQueryStats(ctx)
	for range 5 {
		if _, err := h.checkSecretAccess(reads, "api_token"); err != nil {
			t.Fatal(err)
		}
	}
	if got := stats.Queries(); got != 1 {
		t.Fatalf("five host authorization checks ran %d queries, want 1", got)
	}

	env.installHello(t, "1.1.0")
	updated, err := h.checkSecretAccess(ctx, "api_token")
	if err != nil || updated.Version != "1.1.0" {
		t.Fatalf("first host call after update: version %q, err %v", updated.Version, err)
	}

	if err := env.m.SetGrants(ctx, rec.ID, Grants{Revoked: []string{"secrets"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.SecretGet(ctx, "api_token"); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("first host call after revoke: %v, want permission denied", err)
	}
	if err := env.m.SetEnabled(ctx, rec.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.KVGet(ctx, "missing"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("first host call after disable: %v, want disabled", err)
	}
	if err := env.m.SetEnabled(ctx, rec.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.KVGet(ctx, "missing"); err != nil {
		t.Fatalf("first host call after enable: %v", err)
	}

	// Exercise the uninstall deletes directly with a warm snapshot. Remove
	// disables the plugin first, which would hide a missing purge invalidation.
	var deleteInvalidations int
	env.m.store.publishHostAccessChange = func(context.Context) {
		deleteInvalidations++
	}
	if err := env.m.store.purge(ctx, rec.ID); err != nil {
		t.Fatal(err)
	}
	if deleteInvalidations != 1 {
		t.Fatalf("uninstall published %d host access invalidations, want 1 after commit", deleteInvalidations)
	}
	if _, _, err := h.KVGet(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first host call after uninstall: %v, want not found", err)
	}
}

func TestHostAccessPublicIPGrantsDuringBackfill(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	rec := env.installHello(t, "1.0.0")
	s := env.m.store

	// Model a legacy install with IP declarations and no local host grants.
	const publicHost = "8.8.8.8:8443"
	rec.Manifest.Ether.Permissions.Network = []string{publicHost, "10.0.0.1"}
	raw, err := json.Marshal(rec.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	rec.ManifestRaw = raw
	if err := s.upsert(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component=? AND version=1`, publicIPGrantsBackfill); err != nil {
		t.Fatal(err)
	}

	reads, stats := store.WithQueryStats(ctx)
	_, grants, err := s.hostAccess(reads, rec.ID)
	if err != nil || !slices.Equal(grants.LocalHosts, []string{publicHost}) {
		t.Fatalf("grants while backfill is pending = %v, err %v, want only %s", grants.LocalHosts, err, publicHost)
	}
	if got := stats.Queries(); got != 1 {
		t.Fatalf("host access with pending backfill ran %d queries, want 1", got)
	}

	if err := env.m.SetGrants(ctx, rec.ID, Grants{Revoked: []string{"network"}}); err != nil {
		t.Fatal(err)
	}
	_, grants, err = s.hostAccess(ctx, rec.ID)
	if err != nil || !grants.revoked("network") || len(grants.LocalHosts) != 0 {
		t.Fatalf("grants after network revoke = %+v, err %v", grants, err)
	}

	// The backfill leaves revoked plugins alone. Once recorded complete, an
	// explicit grant edit must be honored without restoring legacy entries.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO schema_migrations(component, version) VALUES (?, 1)`, publicIPGrantsBackfill); err != nil {
		t.Fatal(err)
	}
	if err := env.m.SetGrants(ctx, rec.ID, Grants{LocalHosts: []string{}}); err != nil {
		t.Fatal(err)
	}
	_, grants, err = s.hostAccess(ctx, rec.ID)
	if err != nil || grants.revoked("network") || len(grants.LocalHosts) != 0 {
		t.Fatalf("grants after backfill and explicit edit = %+v, err %v", grants, err)
	}
}

func TestHostAccessCacheInvalidatesOnClusterMessage(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	rec := env.installHello(t, "1.0.0")
	hub := clusterbus.NewHub()
	writer, err := New(Deps{DB: env.m.store.db, Bus: hub.Node("writer")})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := New(Deps{
		DB: env.m.store.db, Bus: hub.Node("reader"),
		Now: func() time.Time { return time.Unix(100, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}
	unsubscribe := reader.SubscribeInvalidations()
	defer unsubscribe()
	h := reader.HostFor(rec.ID)
	if _, _, err := h.KVGet(ctx, "missing"); err != nil {
		t.Fatal(err)
	}

	// The storage write only publishes the host-access invalidation. The
	// reader's fixed clock keeps the fallback expiry out of this check.
	rec.Enabled = false
	if err := writer.store.upsert(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.KVGet(ctx, "missing"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("first host call after cluster invalidation: %v, want disabled", err)
	}
}
