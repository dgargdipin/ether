package catalog

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The tally fold runs when a catalogue write wakes it, never on a timer: an
// idle hour runs no pass, and a write is folded by the pass it wakes.
func TestTallyFoldRunsOnWritesOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChunkTestCatalog(t)
		ctx, cancel := context.WithCancel(t.Context())
		// The horizon starts at the database's clock when it was created;
		// the bubble's clock starts in 2000.
		if _, err := c.db.ExecContext(ctx, `UPDATE catalog_tally_horizon SET ts=? WHERE id=1`, c.now().Unix()); err != nil {
			t.Fatal(err)
		}
		var passes atomic.Int64
		passed := make(chan struct{}, 1)
		c.tallyFoldPassed = func() {
			passes.Add(1)
			select {
			case passed <- struct{}{}:
			default:
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.foldLibraryTalliesLoop(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
		<-passed // the start-up pass
		synctest.Wait()
		start, startPasses := c.tallyFoldRuns.Load(), passes.Load()

		// An idle hour: no write, nothing pending, no pass.
		time.Sleep(time.Hour)
		synctest.Wait()
		if runs, loops := c.tallyFoldRuns.Load()-start, passes.Load()-startPasses; runs != 0 || loops != 0 {
			t.Fatalf("an idle hour ran %d fold passes (%d loop passes)", runs, loops)
		}

		// A write wakes one pass, which folds it.
		released := c.now().Add(-48 * time.Hour)
		if err := c.upsertMany(ctx, []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Woken", Released: released}},
			upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
		<-passed
		synctest.Wait()
		if runs := c.tallyFoldRuns.Load() - start; runs != 1 {
			t.Fatalf("a write ran %d fold passes, want 1", runs)
		}
		var unfolded int
		if err := c.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM catalog_browse_tally_delta)+(SELECT COUNT(*) FROM catalog_facet_tally_delta)
			+(SELECT COUNT(*) FROM catalog_stats_tally_delta)`).Scan(&unfolded); err != nil {
			t.Fatal(err)
		}
		if unfolded != 0 {
			t.Fatalf("the woken pass left %d delta rows", unfolded)
		}
		var n int
		if err := c.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(n),0) FROM catalog_browse_tally WHERE type='movie' AND genre=''`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("folded movie total %d (%v), want 1", n, err)
		}

		// Idle again after the write.
		time.Sleep(time.Hour)
		synctest.Wait()
		if runs, loops := c.tallyFoldRuns.Load()-start, passes.Load()-startPasses; runs != 1 || loops != 1 {
			t.Fatalf("an idle hour after a write ran %d fold passes in all (%d loop passes)", runs, loops)
		}

		// A title released in two hours: its write wakes one pass, and its
		// release one more, which settles it and folds what settling gave
		// back. Nothing else runs.
		if err := c.upsertMany(ctx, []core.Title{{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Later", Released: c.now().Add(2 * time.Hour)}},
			upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
		<-passed
		synctest.Wait()
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		if runs, loops := c.tallyFoldRuns.Load()-start, passes.Load()-startPasses; runs != 3 || loops != 3 {
			t.Fatalf("a write and a release ran %d fold passes in all (%d loop passes), want 3 and 3", runs, loops)
		}
		var pending int
		if err := c.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM catalog_tally_pending)+(SELECT COUNT(*) FROM catalog_browse_tally_delta),
			(SELECT COALESCE(SUM(n),0) FROM catalog_browse_tally WHERE type='movie' AND genre='')`).Scan(&pending, &n); err != nil || pending != 0 || n != 2 {
			t.Fatalf("after the release: %d pending or unfolded rows, movie total %d (%v), want 0 and 2", pending, n, err)
		}
	})
}
