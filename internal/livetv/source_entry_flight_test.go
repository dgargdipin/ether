package livetv

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// A request and the app-availability check it enqueues can find the same
// sources expired at once. Each expired source is read once between them,
// on every cold run, however the two goroutines interleave.
func TestSourceEntryReadsEachExpiredSourceOnce(t *testing.T) {
	s := testService(t, Options{})
	ctx := t.Context()
	var ids []string
	for i := range 4 {
		src, err := s.ImportSource(ctx, Source{ID: fmt.Sprintf("src-%d", i), Name: fmt.Sprintf("IPTV %d", i), Playlist: m3uFixture(fmt.Sprintf("c%d=C%d", i, i))})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, src.ID)
	}
	for run := range 20 {
		s.ExpireSourceCache()
		requestCtx, request := store.WithQueryStats(ctx)
		checkCtx, check := store.WithQueryStats(context.WithoutCancel(ctx))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, read := range []context.Context{requestCtx, checkCtx} {
			wg.Go(func() {
				<-start
				for _, id := range ids {
					if _, err := s.sourceEntry(read, id); err != nil {
						t.Error(err)
					}
				}
			})
		}
		close(start)
		wg.Wait()
		if got := request.Queries() + check.Queries(); got != int64(len(ids)) {
			t.Fatalf("cold run %d read %d source rows for %d sources (request %d, check %d)", run, got, len(ids), request.Queries(), check.Queries())
		}
		t.Logf("cold run %d: request read %d, check read %d", run, request.Queries(), check.Queries())
	}
}

// A reader whose concurrent read was cancelled (its caller's context ended)
// makes its own attempt instead of sharing that error: whether it joined the
// cancelled read or ran after it, it reads the source once and gets it.
func TestSourceEntryJoinerOfFailedLoadReadsItself(t *testing.T) {
	s := testService(t, Options{})
	ctx := t.Context()
	if _, err := s.ImportSource(ctx, Source{ID: "src", Name: "IPTV", Playlist: m3uFixture("a=A")}); err != nil {
		t.Fatal(err)
	}
	for run := range 20 {
		s.ExpireSourceCache()
		leaderCtx, cancel := context.WithCancel(ctx)
		cancel()
		joinCtx, joiner := store.WithQueryStats(ctx)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			_, _ = s.sourceEntry(leaderCtx, "src")
		})
		var e authEntry
		var err error
		wg.Go(func() {
			<-start
			e, err = s.sourceEntry(joinCtx, "src")
		})
		close(start)
		wg.Wait()
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if joiner.Queries() != 1 || e.name != "IPTV" {
			t.Fatalf("run %d: after a cancelled read the reader read %d rows and got %q", run, joiner.Queries(), e.name)
		}
	}
}
