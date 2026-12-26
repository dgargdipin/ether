package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestFrontendClientsCountDistinctAndSurface(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Unix(2_000_000_000, 0)
	clients := newFrontendClients(db, slog.New(slog.NewTextHandler(io.Discard, nil)), func() time.Time { return now })
	clients.observe("plex", "device-one")
	clients.observe("plex", "device-one")
	clients.observe("plex", "device-two")
	clients.observe("silo", "device-one")
	clients.Close()
	counts := clients.counts(t.Context(), []frontend.Protocol{"plex", "silo"})
	if got := counts["plex"]; got != (frontendClientCount{count: 2, known: true}) {
		t.Fatal(got)
	}
	if got := counts["silo"]; got != (frontendClientCount{count: 1, known: true}) {
		t.Fatal(got)
	}
	var raw string
	if err := db.QueryRow(`SELECT device_hash FROM frontend_clients_seen LIMIT 1`).Scan(&raw); err != nil || raw == "device-one" || len(raw) != 64 {
		t.Fatal(raw, err)
	}
	now = now.Add(25 * time.Hour)
	if got := clients.counts(t.Context(), []frontend.Protocol{"plex"})["plex"]; got != (frontendClientCount{known: true}) {
		t.Fatal(got)
	}
}

func TestFrontendClientWithoutIdentifierIsUnknown(t *testing.T) {
	db := store.OpenTest(t)
	clients := newFrontendClients(db, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	clients.observe("plex", "")
	clients.Close()
	counts := clients.counts(t.Context(), []frontend.Protocol{"plex", "silo"})
	if counts["plex"].known {
		t.Fatal("missing device identifier reported exact")
	}
	if !counts["silo"].known {
		t.Fatal("missing Plex identifier affected Silo")
	}
}

func TestFrontendClientCountListBatchesScopedPending(t *testing.T) {
	t.Setenv(operatorpolicy.DisableEnv, "frontend:m3u")
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cfg.Close)
	reg := frontend.NewRegistry(func(frontend.Protocol) frontend.Host { return frontend.Host{} })
	for _, surface := range []frontend.Protocol{"plex", "silo", "jellyfin", "m3u"} {
		if err := reg.Register(sharedFrontend{id: surface}); err != nil {
			t.Fatal(err)
		}
	}

	db := store.OpenTest(t)
	now := time.Unix(2_000_000_000, 0)
	cutoff := now.Add(-24 * time.Hour).Unix()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	clients := &frontendClients{
		db: db, log: log, now: func() time.Time { return now },
		incomplete: make(map[frontend.Protocol]int64),
	}
	clients.writes = store.NewOutbox(store.OutboxOptions[clientDevice, clientObservation]{
		Logger: log, FlushInterval: time.Hour, Apply: clients.record,
	})
	t.Cleanup(clients.Close)

	for _, o := range []clientObservation{
		{clientDevice{"plex", "overlap"}, cutoff},
		{clientDevice{"plex", "shared"}, cutoff},
		{clientDevice{"plex", "expired"}, cutoff - 1},
		{clientDevice{"silo", "silo-only"}, now.Unix()},
		{clientDevice{"m3u", "excluded"}, now.Unix()},
	} {
		if err := clients.record(t.Context(), o.clientDevice, o); err != nil {
			t.Fatal(err)
		}
	}
	// An overlapping key models a write visible in storage while the read
	// still holds a snapshot that includes that write.
	for _, o := range []clientObservation{
		{clientDevice{"plex", "overlap"}, now.Unix()},
		{clientDevice{"plex", "pending"}, cutoff},
		{clientDevice{"plex", "old-pending"}, cutoff - 1},
		{clientDevice{"silo", "shared"}, cutoff},
		{clientDevice{"m3u", "excluded-pending"}, now.Unix()},
	} {
		clients.writes.Enqueue(o.clientDevice, o)
	}
	clients.markIncomplete("plex", cutoff)
	clients.markIncomplete("silo", cutoff-1)

	control := newFrontendControl(reg, cfg)
	control.clientCounts = clients.counts
	ctx, stats := store.WithQueryStats(t.Context())
	list, err := control.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[frontend.Protocol]frontendClientCount{
		"plex":     {count: 3},
		"silo":     {count: 2, known: true},
		"jellyfin": {known: true},
	}
	if len(list) != len(want) {
		t.Fatalf("got %d listed frontends, want %d", len(list), len(want))
	}
	for _, info := range list {
		expected, allowed := want[info.Descriptor.ID]
		got := frontendClientCount{count: info.Status.Clients24h, known: info.Status.Clients24hKnown}
		if !allowed || got != expected {
			t.Errorf("%s count = %+v, want %+v (allowed %t)", info.Descriptor.ID, got, expected, allowed)
		}
	}
	if stats.Queries() != 1 || stats.Rows() != 2 {
		t.Fatalf("got %d queries and %d rows, want one query with only the Plex and Silo groups", stats.Queries(), stats.Rows())
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	counts := clients.counts(cancelled, []frontend.Protocol{"silo", "jellyfin"})
	if counts["silo"] != (frontendClientCount{count: 1}) || counts["jellyfin"] != (frontendClientCount{}) {
		t.Fatalf("failed read must preserve pending counts and leave counts unknown: %+v", counts)
	}
}

func TestFrontendClientCountsBounded(t *testing.T) {
	db := store.OpenTest(t)
	clients := &frontendClients{db: db, now: time.Now}
	ctx, stats := store.WithQueryStats(t.Context())
	if got := clients.counts(ctx, nil); len(got) != 0 || stats.Queries() != 0 {
		t.Fatalf("empty scope returned %v with %d queries", got, stats.Queries())
	}

	surfaces := make([]frontend.Protocol, frontendClientCountBatch+1)
	for i := range surfaces {
		surfaces[i] = frontend.Protocol(fmt.Sprintf("surface-%d", i))
	}
	counts := clients.counts(ctx, surfaces)
	if stats.Queries() != 2 || len(counts) != len(surfaces) {
		t.Fatalf("got %d queries and %d counts, want two queries and %d counts", stats.Queries(), len(counts), len(surfaces))
	}
	for _, surface := range surfaces {
		if got := counts[surface]; got != (frontendClientCount{known: true}) {
			t.Errorf("%s count = %+v, want known zero", surface, got)
		}
	}
}
