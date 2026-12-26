package catalog

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCatalogueGenerationFollowsSharedWrites(t *testing.T) {
	hub := clusterbus.NewHub()
	peer := hub.Node("writer")
	reader := hub.Node("reader")
	connected := false
	c := &Catalog{}
	stop := c.FollowCatalogueChanges(reader, func() bool { return connected })
	defer stop()

	hub.Resync("reader")
	connected = true
	before := c.ContentGeneration()
	if got := c.writeGen.Load(); got != before {
		t.Fatalf("connected generation = %d, want %d", got, before)
	}
	if err := peer.Publish(t.Context(), "catalog-tallies", nil); err != nil {
		t.Fatal(err)
	}
	after := c.ContentGeneration()
	if after <= before || c.writeGen.Load() != after || c.WriteGeneration() != after {
		t.Fatalf("peer commit did not advance the shared cache stamp from %d to %d", before, after)
	}

	connected = false
	if err := reader.Publish(t.Context(), clusterbus.TopicDisconnected, nil); err != nil {
		t.Fatal(err)
	}
	disconnected := c.writeGen.Load()
	if disconnected <= after || c.ContentGeneration() != disconnected {
		t.Fatalf("disconnect generation = %d, want a stable stamp beyond %d", disconnected, after)
	}
	hub.Resync("reader")
	connected = true
	if got := c.writeGen.Load(); got <= disconnected || c.ContentGeneration() != got {
		t.Fatalf("reconnect generation = %d, want a stable stamp beyond %d", got, disconnected)
	}
}

func TestDisconnectedCatalogueGenerationStaysStableDuringFlight(t *testing.T) {
	var g catalogueWriteGeneration
	var revision int64 = 7
	reads := 0
	readRevision := func() (int64, error) {
		reads++
		return revision, nil
	}
	ctx := reqmemo.With(t.Context())
	if err := g.refreshRevision(ctx, readRevision); err != nil {
		t.Fatal(err)
	}
	start := g.Load()
	var flights flight.Group[uint64, uint64]
	finish, err := flights.Do(ctx, start, func(ctx context.Context) (uint64, error) {
		revision++
		if err := g.refreshRevision(ctx, readRevision); err != nil {
			return 0, err
		}
		return g.Load(), nil
	})
	if err != nil || finish != start || reads != 1 {
		t.Fatalf("one flight saw generation %d then %d with %d revision reads (err %v)", start, finish, reads, err)
	}

	if err := g.refreshRevision(reqmemo.With(t.Context()), readRevision); err != nil {
		t.Fatal(err)
	}
	updated := g.Load()
	if updated <= start || reads != 2 {
		t.Fatalf("new request saw generation %d after %d and %d revision reads", updated, start, reads)
	}

	if err := g.refreshRevision(reqmemo.With(t.Context()), readRevision); err != nil {
		t.Fatal(err)
	}
	if got := g.Load(); got != updated {
		t.Fatalf("an unchanged revision changed generation from %d to %d", updated, got)
	}

	revision-- // A concurrent request sampled the earlier revision.
	if err := g.refreshRevision(reqmemo.With(t.Context()), readRevision); err != nil {
		t.Fatal(err)
	}
	if got := g.Load(); got != updated {
		t.Fatalf("an older revision changed generation from %d to %d", updated, got)
	}
}

func TestPageCursorGenerationWinsOverTTL(t *testing.T) {
	cur := cachedBrowse{
		page: core.Page{Items: []core.Title{{Key: core.MovieKey(1)}}},
		gen:  1, minute: 10, at: time.Now(),
	}
	if !pageCursorLive(cur, 1, 11) {
		t.Fatal("fresh cursor with the same generation should survive a minute boundary")
	}
	if pageCursorLive(cur, 2, 11) {
		t.Fatal("fresh cursor from the previous generation must expire")
	}
}

func TestCatalogueCommitMarkersAllowOverlappingRepeatableRead(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL transaction isolation")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	revision := func() int64 {
		t.Helper()
		var n int64
		if err := db.QueryRowContext(ctx, catalogueCommitRevisionSQL).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	begin := func() *sql.Tx {
		t.Helper()
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		return tx
	}
	write := func(tx *sql.Tx, key core.RatingKey) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, "INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'commit-test')", key); err != nil {
			t.Fatal(err)
		}
	}
	before := revision()
	a := begin()
	write(a, core.MovieKey(10))
	write(a, core.MovieKey(11)) // A second statement in the same transaction.
	b := begin()
	write(b, core.MovieKey(12))
	if got := revision(); got != before {
		t.Fatalf("uncommitted writes advanced the revision to %d, want %d", got, before)
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := a.Commit(); err != nil {
		t.Fatalf("disjoint catalogue write lost its repeatable-read transaction: %v", err)
	}
	after := revision()
	if after != before+2 {
		t.Fatalf("two commits advanced the revision from %d to %d", before, after)
	}
	rolledBack := begin()
	write(rolledBack, core.MovieKey(13))
	if err := rolledBack.Rollback(); err != nil {
		t.Fatal(err)
	}

	var folded int
	if err := db.QueryRowContext(ctx, foldCatalogueCommitSQL, 512).Scan(&folded); err != nil || folded < 2 {
		t.Fatalf("folded %d commit markers: %v", folded, err)
	}
	if got := revision(); got != after {
		t.Fatalf("rollback or folding changed the visible revision from %d to %d", after, got)
	}
}

func TestCatalogueBackgroundFoldOrigins(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL commit markers")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	census := store.StartCensus()
	defer census.Stop()

	done, wake := make(chan struct{}), make(chan struct{})
	go c.foldCommitMarkers(ctx, nil, wake, done)
	defer func() { cancel(); <-done }()
	// An unbuffered second wake is accepted only after the first fold
	// returned. No sleep or assumption about the worker's startup time.
	for range 2 {
		select {
		case wake <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	c.runCounterFold(ctx, counterFold{name: "probe", run: func(ctx context.Context, db *sql.DB) (int, bool, error) {
		if got := perftrace.Origin(ctx); got != "catalog fold probe" {
			t.Errorf("counter fold origin = %q", got)
		}
		return 0, false, nil
	}})
	for _, origin := range census.Origins() {
		if origin.Origin == "catalog commit markers" && !origin.Unattributed {
			for _, stmt := range origin.SQL {
				if strings.Contains(stmt.SQL, "viewer_policy_fold_pending") {
					return
				}
			}
		}
	}
	t.Fatal("viewer policy fold missing from commit marker census")
}
