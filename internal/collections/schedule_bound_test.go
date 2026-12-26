package collections

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestColdCollectionScheduleStaysBoundedAfterGrowth(t *testing.T) {
	const origin = "scheduled maintenance"
	ctx := perftrace.WithOrigin(t.Context(), origin)
	db := store.OpenTest(t)
	boot := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := boot
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	title := seedTestShow(t, cat, 101, "A saved pick", boot.AddDate(0, 0, -1))
	addCollections := func(n int, refresh string, built time.Time) {
		t.Helper()
		spec := fmt.Sprintf(`{"name":"Saved picks","mediaType":"show","refresh":%q,"sources":[{"kind":"titles","keys":[%q]}]}`, refresh, title.Key.String())
		if _, err := db.ExecContext(ctx, `WITH RECURSIVE batch(n) AS (
			SELECT 1 UNION ALL SELECT n+1 FROM batch WHERE n<?
		) INSERT INTO collections_specs(spec_json,last_built_at,build_hash,members_plain)
		SELECT ?,?,'fixture-build',1 FROM batch`, n, spec, built.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	addCollections(24, RefreshWeekly, boot)
	svc, err := New(db, cat, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	assertQuiet := func(pass func() int) {
		t.Helper()
		census := store.StartCensus()
		defer census.Stop()
		built := pass()
		census.Stop()
		if built != 0 {
			t.Fatalf("idle pass at %v built %d collections", now, built)
		}
		for _, work := range census.Origins() {
			if work.Origin != origin {
				continue
			}
			if work.Writes != 0 || work.Transactions() != 0 || work.Rows > 4 {
				t.Fatalf("idle pass at %v performed library-sized work: %+v", now, work)
			}
			for _, stmt := range work.SQL {
				if strings.Contains(stmt.SQL, "ORDER BY builtin ASC, id ASC") {
					t.Fatalf("idle pass loaded all collection specs: %s", stmt.SQL)
				}
			}
			return
		}
		t.Fatal("missing scheduled maintenance attribution")
	}
	rebuilds := func() int { return svc.RunDueRebuilds(ctx) }
	maintenance := func() int { return svc.RunDue(ctx) }
	now = boot.Add(15 * time.Minute)
	assertQuiet(rebuilds)

	// Imports from another node only notify this service through the revision.
	addCollections(216, RefreshWeekly, now)
	now = now.Add(15 * time.Minute)
	assertQuiet(rebuilds)
	now = now.Add(15 * time.Minute)
	assertQuiet(maintenance)

	// A stored build from before a backward clock correction is due now.
	// Rebuilding advances the schedule revision because the stamp moves back.
	addCollections(1, RefreshWeekly, now.Add(time.Hour))
	if built := rebuilds(); built != 1 {
		t.Fatalf("future-dated build published %d collections, want 1", built)
	}
	now = now.Add(15 * time.Minute)
	assertQuiet(rebuilds)
	assertQuiet(maintenance)

	addCollections(1, RefreshHourly, now)
	now = now.Add(time.Hour - time.Second)
	assertQuiet(rebuilds)
	now = now.Add(time.Second)
	if built := rebuilds(); built != 1 {
		t.Fatalf("hourly deadline published %d collections, want 1", built)
	}
}

func TestColdCollectionScheduleWithRequestTimeBuiltins(t *testing.T) {
	const origin = "scheduled maintenance"
	const liveTTL = 45 * time.Minute
	ctx := perftrace.WithOrigin(t.Context(), origin)
	db := store.OpenTest(t)
	boot := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	now := boot
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	title := seedTestShow(t, cat, 101, "A saved pick", boot.AddDate(0, 0, -1))
	svc, err := New(db, cat, nil, WithNow(func() time.Time { return now }), WithLiveTTL(liveTTL))
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.EnsureEtherRow(ctx, "ether-row-trending", "Trending", core.CollectionSource{Kind: EtherRowSource("trending")}, "", ""); err != nil {
		t.Fatal(err)
	}
	const liveSlug = "saved-live"
	spec := `{"name":"Saved picks","mediaType":"show","refresh":%q,"sources":[{"kind":"titles","keys":[%q]}]}`
	if _, err := db.ExecContext(ctx, `INSERT INTO collections_specs(slug,builtin,spec_json,last_built_at,build_hash,members_plain)
		VALUES (?,1,?,?,'fixture-build',1)`, liveSlug, fmt.Sprintf(spec, RefreshLive, title.Key.String()), boot.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO collections_specs(owner_user_id,spec_json,last_built_at,build_hash,members_plain)
		VALUES (42,?,?,'fixture-build',1)`, `{"name":"Empty private list","refresh":"weekly","sources":[{"kind":"titles"}]}`, boot.Unix()); err != nil {
		t.Fatal(err)
	}
	for i, count := range []int{240, 2160} {
		// The census settles the fixture's future-dated weekly builds before
		// measuring idle work. Start from those newly published build stamps.
		if _, err := db.ExecContext(ctx, `WITH RECURSIVE batch(n) AS (
			SELECT 1 UNION ALL SELECT n+1 FROM batch WHERE n<?
		) INSERT INTO collections_specs(spec_json,last_built_at,build_hash,members_plain)
		SELECT ?,?,'fixture-build',1 FROM batch`, count, fmt.Sprintf(spec, RefreshWeekly, title.Key.String()), boot.Unix()); err != nil {
			t.Fatal(err)
		}
		now = boot.Add(time.Duration(i+1) * 15 * time.Minute)
		census := store.StartCensus()
		built := svc.RunDueRebuilds(ctx)
		census.Stop()
		if built != 0 {
			t.Fatalf("idle pass at %v built %d collections", now, built)
		}
		found := false
		for _, work := range census.Origins() {
			if work.Origin == origin {
				found = true
				if work.Rows > 5 || work.Writes != 0 || work.Transactions() != 0 {
					t.Fatalf("idle pass at %v did more than read the queue, revision, bound and two built-ins: %+v", now, work)
				}
			}
		}
		if !found {
			t.Fatal("missing scheduled maintenance attribution")
		}
	}
	now = boot.Add(liveTTL)
	if built := svc.RunDueRebuilds(ctx); built != 1 {
		t.Fatalf("live deadline published %d collections, want 1", built)
	}
	// A late build-state change can bring work forward without a local hint.
	now = now.Add(time.Minute)
	if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET build_hash='' WHERE slug=?`, liveSlug); err != nil {
		t.Fatal(err)
	}
	if built := svc.RunDueRebuilds(ctx); built != 1 {
		t.Fatalf("late invalidation published %d collections, want 1", built)
	}
	svc.RunDue(ctx)
	var privateExists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM collections_specs WHERE owner_user_id=42)`).Scan(&privateExists); err != nil || privateExists {
		t.Fatalf("maintenance left an empty private list: exists=%v, err=%v", privateExists, err)
	}
}
