package store

import (
	"testing"
	"time"
)

func TestSQLiteUpgradeStepEstimateIgnoresPartialIndexes(t *testing.T) {
	ctx := t.Context()
	db, err := openSQLite(ctx, ":memory:", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE measured(id INTEGER PRIMARY KEY, value INTEGER);
		INSERT INTO measured VALUES (1,1),(3,0),(4,0),(100,0);
		CREATE INDEX measured_full ON measured(value);
		CREATE INDEX measured_partial ON measured(value) WHERE value=1;
		ANALYZE measured;
		UPDATE sqlite_stat1 SET stat='900 1' WHERE idx='measured_partial';`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var sample upgradeRowSample
	sample.measure(ctx, tx, "measured", 1, true)
	if sample.estimated != 4 {
		t.Fatalf("total is %d, want 4 from the full index, excluding the partial one", sample.estimated)
	}
}

func TestUpgradeStepProgressEstimatesOnlyMeasuredWork(t *testing.T) {
	var progress upgradeRowProgress
	start := time.Now()
	progress.commit(upgradeRowSample{rows: 1, estimated: 4, measured: true, fromStart: true}, start)
	progress.commit(upgradeRowSample{rows: 1}, start.Add(15*time.Second))
	if got := progress.view(start.Add(15 * time.Second)); got.RowsDone != 2 || got.ETASeconds != 0 {
		t.Fatalf("early progress = %+v", got)
	}
	progress.commit(upgradeRowSample{rows: 1}, start.Add(30*time.Second))
	if got := progress.view(start.Add(30 * time.Second)); got.RowsDone != 3 || got.EstimatedRows != 4 || got.ETASeconds != 15 {
		t.Fatalf("estimated progress = %+v", got)
	}
	if got := progress.view(start.Add(2 * time.Minute)); got.ETASeconds != 0 {
		t.Fatalf("stale progress gave an ETA: %+v", got)
	}
	progress.commit(upgradeRowSample{rows: 1, complete: true}, start.Add(2*time.Minute))
	if got := progress.view(start.Add(2 * time.Minute)); got.RowsDone != 4 || got.ETASeconds != 0 {
		t.Fatalf("finished copy progress = %+v", got)
	}
	var resumed upgradeRowProgress
	resumed.commit(upgradeRowSample{rows: 1}, start)
	resumed.commit(upgradeRowSample{rows: 2}, start.Add(time.Minute))
	if got := resumed.view(start.Add(time.Minute)); got.RowsDone != 3 ||
		!got.SinceOpen || got.EstimatedRows != 0 || got.ETASeconds != 0 {
		t.Fatalf("partial work was presented as a whole-copy count: %+v", got)
	}
}

func TestUpgradeProgressChoosesLongestRecentEstimate(t *testing.T) {
	db := OpenTest(t)
	now := time.Now()
	migrationStep := func(name string, rows int64, age time.Duration) *onlineStep {
		step := &onlineStep{m: migration{component: name, version: 1}, kind: onlineBackfill}
		step.backfill.commit(upgradeRowSample{rows: 10, estimated: 1000, fromStart: true}, now.Add(-age-30*time.Second))
		step.backfill.commit(upgradeRowSample{rows: 10}, now.Add(-age-15*time.Second))
		step.backfill.commit(upgradeRowSample{rows: rows}, now.Add(-age))
		return step
	}
	slow := migrationStep("slow", 10, time.Second)
	fast := migrationStep("fast", 400, time.Second)
	stale := migrationStep("stale", 1, 2*time.Minute)
	p := &onlineUpgrade{gate: &writeGate{}, steps: []*onlineStep{fast, stale, slow}}
	p.setWorking("fast/1")
	if got := p.longestEstimate(db, now); got.Migration != "slow/1" || got.Progress.ETASeconds == 0 {
		t.Fatalf("longest estimate: %+v", got)
	}
	slow.finished = true
	if got := p.longestEstimate(db, now); got.Migration != "fast/1" {
		t.Fatalf("after the longest step finished, estimate: %+v", got)
	}
	p.gate.walHolding.Store(true)
	if got := p.longestEstimate(db, now); got.Activity != "" {
		t.Fatalf("estimate during a WAL wait: %+v", got)
	}
}
