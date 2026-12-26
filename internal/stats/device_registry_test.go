package stats

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDeviceRegistryRestartNeverReusesID(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir()
	open := func() *sql.DB {
		db, err := store.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	first := New(db, Options{})
	phone := first.Dashboard().SeeDevice("phone", "Old name", "iOS")
	tv := first.Dashboard().SeeDevice("tv", "Living Room", "tvOS")
	if phone.ID < 2 || tv.ID <= phone.ID {
		t.Fatalf("initial IDs: %v %v", phone, tv)
	}
	first.Dashboard().SeeDevice("phone", "New name", "iOS")
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open()
	defer db.Close()
	second := New(db, Options{})
	defer second.Close(ctx)
	if got := second.Dashboard().SeeDevice("phone", "", ""); got.ID != phone.ID || got.Name != "New name" {
		t.Fatalf("restored phone: %v", got)
	}
	if got := second.Dashboard().SeeDevice("tv", "", ""); got.ID != tv.ID {
		t.Fatalf("restored tv: %v", got)
	}
	laptop := second.Dashboard().SeeDevice("laptop", "Laptop", "Linux")
	if laptop.ID <= tv.ID {
		t.Fatalf("reused historical ID: %v <= %v", laptop, tv)
	}
	// The allocating observation returns only after its identity is durable, even
	// without a graceful close or metadata-update flush on the allocating service.
	third := New(db, Options{})
	defer third.Close(ctx)
	if got := third.Dashboard().SeeDevice("laptop", "", ""); got.ID != laptop.ID {
		t.Fatalf("unflushed identity: %v want %v", got, laptop)
	}
	other := third.Dashboard().SeeDevice("other", "", "")
	if other.ID <= laptop.ID {
		t.Fatalf("counter not durable: %v", other)
	}
}

func TestDeviceRegistrySeedsHistoricalHighWater(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, statement := range []string{
		`CREATE TABLE stats_device_registry_counter(id INTEGER PRIMARY KEY,next_id INTEGER NOT NULL)`,
		`INSERT INTO stats_device_registry_counter VALUES(1,2)`,
		`CREATE TABLE stats_device_registry(id INTEGER PRIMARY KEY,client_identifier TEXT UNIQUE,name TEXT,platform TEXT,created_at INTEGER)`,
		`CREATE TABLE state_history(device_id INTEGER NOT NULL)`,
		`INSERT INTO state_history VALUES(83),(7)`,
	} {
		if _, err = db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	r := newDeviceRegistry(db, slog.Default())
	defer r.close(context.Background())
	if _, err = r.load(); err != nil {
		t.Fatal(err)
	}
	dev, err := r.allocate(t.Context(), Device{ClientIdentifier: "new", CreatedAt: time.Now().Unix()})
	if err != nil || dev.ID <= 83 {
		t.Fatalf("historical collision: %v %v", dev, err)
	}
}

func TestDeviceRegistryConcurrentServicesShareIdentity(t *testing.T) {
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a, b := New(db, Options{}), New(db, Options{})
	defer a.Close(context.Background())
	defer b.Close(context.Background())
	var wg sync.WaitGroup
	results := make(chan Device, 2)
	for _, svc := range []*Service{a, b} {
		wg.Add(1)
		go func(svc *Service) { defer wg.Done(); results <- svc.Dashboard().SeeDevice("shared", "Phone", "iOS") }(svc)
	}
	wg.Wait()
	close(results)
	var id int64
	for device := range results {
		if device.ID < 2 {
			t.Fatalf("missing identity %v", device)
		}
		if id != 0 && id != device.ID {
			t.Fatalf("divergent identity: %d/%d", id, device.ID)
		}
		id = device.ID
	}
	next := a.Dashboard().SeeDevice("fresh", "", "")
	if next.ID <= id {
		t.Fatalf("ID reused: %v", next)
	}
}

func TestDeviceRegistryCapsLegacyRowsAndNewAllocations(t *testing.T) {
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `WITH RECURSIVE ids(id) AS (
		SELECT 2 UNION ALL SELECT id+1 FROM ids WHERE id<=?
	) INSERT INTO stats_device_registry(id,client_identifier,name,platform,created_at)
	SELECT id, 'legacy-' || id, '', '', 0 FROM ids`, maxDevices)
	if err != nil {
		t.Fatal(err)
	}
	svc := New(db, Options{})
	defer svc.Close(context.Background())
	if got := len(svc.Dashboard().Devices()); got != maxDevices {
		t.Fatalf("reloaded %d devices, want %d", got, maxDevices)
	}
	if got := svc.Dashboard().SeeDevice("unknown", "", ""); got.ID != 1 {
		t.Fatalf("overflow client received ID %d", got.ID)
	}
	// A second registry may have stale in-memory capacity. Its allocator
	// must also refuse to create a durable row.
	if got, err := svc.dash.registry.allocate(t.Context(), Device{ClientIdentifier: "unknown"}); err != nil || got.ID != 1 {
		t.Fatalf("registry allocation = %v, %v, want anonymous", got, err)
	}
}

func TestDeviceRegistryWorkerKeepsAllocationQueryStats(t *testing.T) {
	db := store.OpenTest(t)
	svc := New(db, Options{})
	defer svc.Close(context.Background())
	ctx, cancel := context.WithCancel(t.Context())
	ctx, queries := store.WithQueryStats(ctx)
	cancel() // Accepted allocations have the registry's own deadline.
	device := svc.dash.seeDeviceContext(ctx, "first-play", "Player", "Emby")
	if device.ID <= 1 {
		t.Fatalf("device = %+v, want a durable ID", device)
	}
	if got := queries.Queries(); got != 2 {
		t.Fatalf("allocation SQL counted on caller = %d, want 2", got)
	}
}

func TestDeviceRegistryBatchKeepsEachAllocationWithItsCaller(t *testing.T) {
	r := newDeviceRegistry(store.OpenTest(t), slog.Default())
	if _, err := r.load(); err != nil {
		t.Fatal(err)
	}
	first, firstStats := store.WithQueryStats(t.Context())
	second, secondStats := store.WithQueryStats(t.Context())
	batch := []deviceRequest{
		{device: Device{ClientIdentifier: "first"}, allocate: true, done: make(chan deviceResult, 1), queryStats: first},
		{device: Device{ClientIdentifier: "second"}, allocate: true, done: make(chan deviceResult, 1), queryStats: second},
	}
	r.apply(batch)
	for i, stats := range []*store.QueryStats{firstStats, secondStats} {
		result := <-batch[i].done
		if result.err != nil || result.device.ID <= 1 || stats.Queries() != 2 {
			t.Fatalf("allocation %d: device=%+v err=%v queries=%d", i, result.device, result.err, stats.Queries())
		}
	}
}

func TestPlaybackDeviceSettlementCollectsClosedAllocationStatements(t *testing.T) {
	db := store.OpenTest(t)
	svc := New(db, Options{AsyncObservations: true})
	defer svc.Close(context.Background())
	registry := svc.dash.registry
	if registry.localWrites != nil {
		// Exercise the durable allocator on either test backend.
		if err := registry.localWrites.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		registry.localWrites = nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	traceCtx, queries := store.WithQueryStats(ctx)
	queries.TrackAllStatements()
	queries.TrackOpenStatements()
	checkBlocked := func() {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancel()
		if err := svc.WaitForPlaybackDeviceAllocations(wait); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("settlement passed with accepted work blocked: %v", err)
		}
	}
	checkStatements := func(stats *store.QueryStats) {
		t.Helper()
		var counter, upsert int64
		for _, st := range stats.Statements() {
			switch {
			case strings.HasPrefix(st.SQL, "UPDATE stats_device_registry_counter SET next_id=next_id+1"):
				counter += st.Count
			case strings.HasPrefix(st.SQL, "INSERT INTO stats_device_registry(id,client_identifier,name,platform,created_at) SELECT"):
				upsert += st.Count
			default:
				continue
			}
			if st.Open != 0 {
				t.Fatal("device allocation statement still open after settlement")
			}
		}
		if counter != 1 || upsert != 1 {
			t.Fatalf("allocation statements counted: counter=%d upsert=%d", counter, upsert)
		}
	}

	// Hold the real playback outbox before it can hand work to the allocator.
	const row = "queued-play"
	svc.vmu.Lock()
	turn := svc.enqueuePlayWrite(row)
	svc.vmu.Unlock()
	releaseTurn := sync.OnceFunc(func() { svc.finishPlayWrite(row, turn) })
	defer releaseTurn()
	now := time.Now()
	play := playSnapshot{p: core.PlaySession{ID: row, ClientID: "queued-device", Key: core.MovieKey(1), StartedAt: now}, at: now}
	if err := svc.enqueuePlayObservation(traceCtx, row, play, nil); err != nil {
		t.Fatal(err)
	}
	checkBlocked()
	releaseTurn()
	if err := svc.WaitForPlaybackDeviceAllocations(ctx); err != nil {
		t.Fatal(err)
	}
	checkStatements(queries)

	// Hand a request to the registry without a waiting caller. Neither play
	// outbox has work, but the accepted allocation still has to settle.
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	detachedCtx, detached := store.WithQueryStats(ctx)
	detached.TrackAllStatements()
	detached.TrackOpenStatements()
	result := make(chan deviceResult, 1)
	registry.requests <- deviceRequest{device: Device{ClientIdentifier: "detached-device"}, allocate: true, done: result, queryStats: detachedCtx}
	checkBlocked()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := svc.WaitForPlaybackDeviceAllocations(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-result:
		if got.err != nil || got.device.ID <= 1 {
			t.Fatalf("detached device allocation result: %+v", got)
		}
	default:
		t.Fatal("registry checkpoint returned before acknowledging the accepted allocation")
	}
	checkStatements(detached)
}
