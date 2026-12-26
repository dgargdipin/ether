package store

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/perftrace"
)

// Work a request starts on a context without its QueryStats is the
// request's: on its own goroutine, a child, or a grandchild whose parent ran
// no statement. Work nobody started and nothing names is unattributed, and
// work a named loop runs is neither.
func TestRequestLineageAttributesDetachedWork(t *testing.T) {
	if !TracebackAncestors() {
		// The runtime reads GODEBUG only at start: run again with it.
		cmd := exec.Command(os.Args[0], "-test.run=^TestRequestLineageAttributesDetachedWork$", "-test.count=1")
		cmd.Env = append(os.Environ(), "GODEBUG=tracebackancestors=16")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("with GODEBUG=tracebackancestors: %v\n%s", err, out)
		}
		return
	}
	ctx := context.Background()
	db, err := OpenPath(ctx, filepath.Join(t.TempDir(), "lineage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	other, err := OpenPath(ctx, filepath.Join(t.TempDir(), "other.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	domain, err := LineageDomain(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if otherDomain, err := LineageDomain(ctx, other); err != nil || otherDomain == domain {
		t.Fatalf("two databases share lineage domain %q (%v)", domain, err)
	}
	TrackRequestLineage(true)
	defer TrackRequestLineage(false)

	query := func(ctx context.Context, sql string) {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, sql).Scan(&n); err != nil {
			t.Error(err)
		}
	}
	// A loop that existed before the request: its work has no lineage.
	loopWork := make(chan string)
	loopAck := make(chan struct{})
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		for sql := range loopWork {
			query(context.Background(), sql)
			query(perftrace.WithOrigin(context.Background(), "named loop"), sql+" + 0")
			// Another database's work is another App's concern.
			var n int
			if err := other.QueryRowContext(context.Background(), sql+" + 1").Scan(&n); err != nil {
				t.Error(err)
			}
			loopAck <- struct{}{}
		}
	}()

	requestCtx, stats := WithQueryStats(ctx)
	var lineage RequestLineage
	done := make(chan struct{})
	go func() {
		defer close(done)
		release := BindRequestLineage(requestCtx, domain)
		query(requestCtx, `SELECT 1`)
		query(context.Background(), `SELECT 2`)
		var wg sync.WaitGroup
		wg.Go(func() { query(context.Background(), `SELECT 3`) })
		started := make(chan struct{})
		wg.Go(func() {
			// A grandchild started by a goroutine that runs no statement.
			var inner sync.WaitGroup
			inner.Go(func() { <-started; query(DetachQueryStats(requestCtx), `SELECT 4`) })
			close(started)
			inner.Wait()
		})
		wg.Wait()
		// A grandchild whose parent exits before it runs a statement: only
		// GODEBUG=tracebackancestors still names its request.
		orphaned := make(chan struct{})
		go func() {
			go func() {
				defer close(orphaned)
				_, ancestors := currentGoroutine()
				for {
					if _, live := allGoroutineParents()[ancestors[0]]; !live {
						break
					}
					runtime.Gosched()
				}
				query(context.Background(), `SELECT 8`)
			}()
		}()
		<-orphaned
		for _, sql := range []string{`SELECT 5`, `SELECT 6`} {
			loopWork <- sql
			<-loopAck
		}
		lineage = release()
	}()
	<-done
	close(loopWork)
	<-loopDone

	counts := map[string]int64{}
	for _, st := range stats.Statements() {
		counts[st.SQL] = st.Count
	}
	for _, sql := range []string{`SELECT 1`, `SELECT 2`, `SELECT 3`, `SELECT 4`, `SELECT 8`} {
		if counts[sql] != 1 {
			t.Errorf("%s: recorded %d times in the request, want 1 (%v)", sql, counts[sql], counts)
		}
	}
	for _, sql := range []string{`SELECT 5`, `SELECT 6`, `SELECT 5 + 0`, `SELECT 6 + 0`} {
		if counts[sql] != 0 {
			t.Errorf("%s: a loop's work was recorded in the request", sql)
		}
	}
	detached := map[string]bool{}
	for _, st := range lineage.Detached {
		detached[st.SQL] = true
	}
	if len(detached) != 4 || !detached[`SELECT 2`] || !detached[`SELECT 3`] || !detached[`SELECT 4`] || !detached[`SELECT 8`] {
		t.Errorf("detached %v, want SELECT 2, 3, 4 and 8", detached)
	}
	unattributed := map[string]bool{}
	for _, st := range lineage.Unattributed {
		unattributed[st.SQL] = true
	}
	if len(unattributed) != 2 || !unattributed[`SELECT 5`] || !unattributed[`SELECT 6`] {
		t.Errorf("unattributed %v, want SELECT 5 and 6", unattributed)
	}

	// Background work is counted by origin, on its own database only.
	byOrigin := map[string]int64{}
	unnamed := int64(0)
	for _, w := range LineageBackground(domain) {
		if w.Named {
			byOrigin[w.Origin] += w.Statements
		} else {
			unnamed += w.Statements
		}
	}
	if byOrigin["named loop"] != 2 || unnamed != 2 {
		t.Errorf("background work %v and %d unnamed, want 2 from the named loop and 2 unnamed", byOrigin, unnamed)
	}

	// Once released, the same goroutines' work is no request's.
	after, afterStats := WithQueryStats(ctx)
	_ = after
	query(context.Background(), `SELECT 7`)
	if len(afterStats.Statements()) != 0 {
		t.Error("work after release was recorded")
	}
}
