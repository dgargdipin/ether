package flows

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestOutboxDrainsPastDeletedFlowInTriggerSnapshot(t *testing.T) {
	ctx := t.Context()
	clk := newFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	st := openTestSQLStore(t, clk)
	eng := NewEngine(EngineOptions{Store: st, Now: clk.Now})
	save := func(name, pattern string) *Flow {
		t.Helper()
		f, err := st.SaveFlow(ctx, Flow{
			Name: name, Enabled: true,
			Graph: Graph{Nodes: []Node{{
				ID: "trigger", Kind: NodeTriggerEvent,
				Config: mustRawJSON(t, EventTriggerConfig{Events: []string{pattern}}),
			}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	deleted := save("Deleted flow", "fixture.first")
	active := save("Active flow", "fixture.*")
	if err := eng.ReloadFlows(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteFlow(ctx, deleted.ID); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		ev := newTestEvent(name, "fixture."+name, events.Correlation{}, nil)
		if inserted, err := eng.outbox.Enqueue(ctx, ev); err != nil || !inserted {
			t.Fatalf("enqueue %s: inserted=%v err=%v", name, inserted, err)
		}
	}
	if !eng.drainOutbox(ctx) {
		t.Fatal("outbox drain failed with a deleted trigger in the snapshot")
	}
	if pending, err := eng.outbox.ListPending(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("pending outbox after drain: %v, %v", pending, err)
	}
	for _, id := range []string{"first", "second"} {
		run, err := st.GetRun(ctx, EventRunID(active.ID, "trigger", id))
		if err != nil || run.EventID != id {
			t.Fatalf("active flow run for %s: %+v, %v", id, run, err)
		}
	}
	if exists, err := st.RunExists(ctx, EventRunID(deleted.ID, "trigger", "first")); err != nil || exists {
		t.Fatalf("deleted flow disposition exists: %v, %v", exists, err)
	}
}

func TestFlowDispositionPrunePreservesReplayWindowAndOutbox(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(now)
	st := openTestSQLStore(t, clk)
	f, err := st.SaveFlow(ctx, Flow{Name: "Retention", Graph: Graph{SchemaVersion: SchemaVersion}})
	if err != nil {
		t.Fatal(err)
	}
	old := now.Add(-defaultOutboxMaxAge - time.Hour)
	outbox := NewOutboxStore(st.db, clk.Now)
	admit := func(eventID string, at time.Time, status RunStatus) {
		t.Helper()
		id := EventRunID(f.ID, "trigger", eventID)
		run := Run{FlowID: f.ID, admission: &eventAdmission{id: id, eventID: eventID}}
		if status != "" {
			run.ID, run.Status, run.StartedAt = id, status, at
		}
		if _, _, err := st.CommitOutboxEvent(ctx, 0, at, []Run{run}, nil); err != nil {
			t.Fatal(err)
		}
	}
	admit("old", old, "")
	admit("pending", old, "")
	admit("active", old, RunPending)
	admit("recent", now.Add(-time.Hour), RunCompleted)
	if _, err := st.db.ExecContext(ctx, `INSERT INTO flows_event_dispositions(id, flow_id) VALUES(?, ?)`,
		EventRunID(f.ID, "trigger", "legacy"), f.ID); err != nil {
		t.Fatal(err)
	}
	clk.Set(old)
	for _, id := range []string{"pending", "legacy"} {
		if _, err := outbox.Enqueue(ctx, newTestEvent(id, "fixture.event", events.Correlation{}, nil)); err != nil {
			t.Fatal(err)
		}
	}
	clk.Set(now)

	check := func(eventID string, want bool) {
		t.Helper()
		var exists bool
		err := st.db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM flows_event_dispositions WHERE id=?
		)`, EventRunID(f.ID, "trigger", eventID)).Scan(&exists)
		if err != nil || exists != want {
			t.Fatalf("disposition for %s: exists=%v, want %v, err=%v", eventID, exists, want, err)
		}
	}
	if _, err := st.PruneHistory(ctx, now, 0); err != nil {
		t.Fatal(err)
	}
	check("old", false)
	check("pending", true)
	check("active", true)
	check("recent", true)
	check("legacy", true)
	if _, err := st.GetRun(ctx, EventRunID(f.ID, "trigger", "recent")); err != ErrNotFound {
		t.Fatalf("completed run survived pruning: %v", err)
	}
	admit("recent", now, RunPending)
	if _, err := st.GetRun(ctx, EventRunID(f.ID, "trigger", "recent")); err != ErrNotFound {
		t.Fatalf("duplicate event within the replay window recreated a run: %v", err)
	}

	pending, err := outbox.ListPending(ctx, 2)
	if err != nil || len(pending) != 2 || pending[0].EventID != "pending" || pending[1].EventID != "legacy" {
		t.Fatalf("pending envelope: %v, %v", pending, err)
	}
	if err := outbox.Ack(ctx, pending[0].ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.PruneAcked(ctx, now.Add(-defaultOutboxMaxAge)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PruneHistory(ctx, time.Time{}, 0); err != nil {
		t.Fatal(err)
	}
	check("pending", false)
	check("legacy", true)
	clk.Advance(defaultOutboxMaxAge + time.Hour)
	if _, err := st.PruneHistory(ctx, time.Time{}, 0); err != nil {
		t.Fatal(err)
	}
	check("recent", false)
	check("legacy", true)
	check("active", true)
	admit("legacy", clk.Now(), RunPending)
	if _, err := st.GetRun(ctx, EventRunID(f.ID, "trigger", "legacy")); err != ErrNotFound {
		t.Fatalf("old pending legacy event recreated a run: %v", err)
	}
	if err := outbox.Ack(ctx, pending[1].ID, clk.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PruneHistory(ctx, time.Time{}, 0); err != nil {
		t.Fatal(err)
	}
	check("legacy", false)
}

func TestFlowDispositionIndexBuildsAfterPopulatedOpen(t *testing.T) {
	ctx := t.Context()
	opts := store.Options{DataDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)}
	if target, ok := store.NewTestPostgresTarget(t); ok {
		opts.URL = target
	}
	open := func(ctx context.Context, opts store.Options) *SQLStore {
		t.Helper()
		db, _, err := store.OpenWith(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return NewSQLStore(db)
	}
	previous := open(store.WithMigrationCeiling(ctx, map[string]int{"flows": 7}), opts)
	f, err := previous.SaveFlow(ctx, Flow{Name: "Populated upgrade", Graph: Graph{SchemaVersion: SchemaVersion}})
	if err != nil {
		t.Fatal(err)
	}
	const seeded = 1500
	if _, err := previous.db.ExecContext(ctx, `WITH RECURSIVE receipt(n) AS (
		SELECT 1 UNION ALL SELECT n+1 FROM receipt WHERE n<?
	) INSERT INTO flows_event_dispositions(id,flow_id)
	SELECT 'legacy-' || CAST(n AS TEXT), ? FROM receipt`, seeded, f.ID); err != nil {
		t.Fatal(err)
	}
	if err := previous.db.Close(); err != nil {
		t.Fatal(err)
	}

	opts.OnlineUpgrade = true
	opts.DeferPostgresIndexes = true
	opts.DeferPlannerStats = true
	opts.DeferMigrationScan = true
	current := open(ctx, opts)
	if ready, err := current.eventDispositionIndexReady(ctx); err != nil || ready {
		t.Fatalf("index at populated startup: ready=%v err=%v, want deferred", ready, err)
	}
	assertLegacyCount := func(want int) {
		t.Helper()
		var count int
		if err := current.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM flows_event_dispositions
			WHERE recorded_at_ms=0 AND event_id=''`).Scan(&count); err != nil || count != want {
			t.Fatalf("legacy dispositions: %d, want %d, err=%v", count, want, err)
		}
	}
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	if err := current.pruneEventDispositions(ctx, now); err != nil {
		t.Fatal(err)
	}
	assertLegacyCount(seeded)
	if current.dialect == store.Postgres {
		store.RunDeferredPostgresIndexes(ctx, current.db, nil, opts.Logger)
	} else if err := store.FinishOnlineUpgrade(ctx, current.db); err != nil {
		t.Fatal(err)
	}
	if ready, err := current.eventDispositionIndexReady(ctx); err != nil || !ready {
		t.Fatalf("index after background upgrade: ready=%v err=%v", ready, err)
	}
	if err := current.pruneEventDispositions(ctx, now); err != nil {
		t.Fatal(err)
	}
	assertLegacyCount(seeded - store.PruneBatch)
}
