package usenet

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// Under sustained viewer and background load, with seeks canceling
// background requests mid-article, changing usenet.prefetchSharePercent live
// never opens more sockets than a provider's connection limit (counted by
// the servers themselves, which refuse any connection over it), background
// prefetch holds no more than the new share once the slots it already held
// are released, a raised share admits more background work, and viewers'
// reads keep being served.
//
// A canceled request drops its socket while the server may still count it,
// so a redial can be refused. Such a refusal must be retried as server
// teardown, never learned as a lower connection limit.
func TestPrefetchShareChangesUnderLoadRespectConnectionLimits(t *testing.T) {
	const (
		latency = 15 * time.Millisecond
		ids     = 64
		// A closed socket stays counted this long: slow to retire.
		teardown = 40 * time.Millisecond
		// A seek's article takes this long to answer, so it is always
		// canceled mid-request: the server counts the dropped socket for
		// seekDelay+teardown.
		seekDelay = 100 * time.Millisecond
		seekers   = 4
		// A redial refused during teardown is retried after this pause (and
		// up to twice it), longer than the server takes to retire a socket,
		// as the default 500 ms is for real servers.
		refusalPause = 200 * time.Millisecond
		// Slots held above a reduced cap are kept until their request ends,
		// a refused redial's pause included.
		grace = 250*time.Millisecond + 2*refusalPause
		phase = grace + 500*time.Millisecond
	)
	type prov struct {
		s     *nntptest.Server
		p     config.UsenetProvider
		conns int
	}
	var provs []prov
	for i, conns := range []int{8, 6} {
		s := nntptest.Start(t, nntptest.Options{MaxConns: conns, Latency: latency, TeardownDelay: teardown})
		for n := range ids {
			addSeg(t, s, fmt.Sprintf("a%d@x", n), []byte(fmt.Sprintf("article %d", n)))
		}
		p := s.Provider(fmt.Sprintf("p%d", i), conns)
		p.Priority = i
		provs = append(provs, prov{s, p, conns})
	}
	// Seek articles: a request for one is canceled as soon as a server
	// starts answering it (started), like a chunk of a position the viewer
	// left. The server still counts the dropped socket while it finishes
	// the answer and tears it down.
	var started sync.Map // article id -> chan struct{}
	for _, pr := range provs {
		for n := range seekers * 4 {
			addSeg(t, pr.s, fmt.Sprintf("s%d@x", n), []byte(fmt.Sprintf("seek %d", n)))
		}
		pr.s.SetFault(func(cmd, arg string) nntptest.Fault {
			if cmd != "BODY" || !strings.HasPrefix(arg, "s") {
				return nntptest.Fault{}
			}
			if ch, ok := started.LoadAndDelete(arg); ok {
				close(ch.(chan struct{}))
			}
			return nntptest.Fault{Delay: seekDelay}
		})
	}
	providers := []config.UsenetProvider{provs[0].p, provs[1].p}
	share := func(percent int) config.Usenet {
		return config.Usenet{Providers: providers, MinIdle: -1, PrefetchSharePercent: percent}
	}
	f := newFetcher(t, providers, Options{
		PrefetchFraction: share(50).PrefetchFraction(),
		limits:           limitTiming{refusalPause: refusalPause},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		wg          sync.WaitGroup
		next        atomic.Int64
		liveDone    atomic.Int64
		prefetchErr atomic.Int64
		liveErr     atomic.Value
	)
	load := func(prio core.Priority) {
		defer wg.Done()
		for ctx.Err() == nil {
			id := fmt.Sprintf("a%d@x", next.Add(1)%ids)
			_, err := f.Body(ctx, id, nil, prio)
			if ctx.Err() != nil {
				return
			}
			switch {
			case err != nil && prio == core.PriorityLive:
				liveErr.Store(err)
			case err != nil:
				prefetchErr.Add(1)
			case prio == core.PriorityLive:
				liveDone.Add(1)
			}
		}
	}
	for range 32 {
		wg.Add(1)
		go load(core.PriorityPrefetch)
	}
	for range 3 {
		wg.Add(1)
		go load(core.PriorityLive)
	}
	var canceled atomic.Int64
	seek := func(k int) {
		defer wg.Done()
		for n := 0; ctx.Err() == nil; n++ {
			id := fmt.Sprintf("s%d@x", k*4+n%4)
			ch := make(chan struct{})
			started.Store(id, ch)
			sctx, scancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = f.Body(sctx, id, nil, core.PriorityPrefetch)
			}()
			select {
			case <-ch:
				canceled.Add(1)
			case <-done:
			case <-ctx.Done():
			}
			scancel()
			<-done
			started.Delete(id)
		}
	}
	for k := range seekers {
		wg.Add(1)
		go seek(k)
	}

	type phaseResult struct {
		percent     int
		maxPrefetch []int
		live        int64
	}
	var results []phaseResult
	for _, percent := range []int{50, 25, 90} {
		f.UpdateConfig(share(percent))
		frac := share(percent).PrefetchFraction()
		changed := time.Now()
		res := phaseResult{percent: percent, maxPrefetch: make([]int, len(provs))}
		live0 := liveDone.Load()
		for time.Since(changed) < phase {
			for i, pr := range provs {
				// Actual sockets, as the server counts them.
				if active := pr.s.Stats().Active; active > pr.conns {
					t.Fatalf("share %d%%: provider %d has %d sockets open, limit %d", percent, i, active, pr.conns)
				}
				st := statsFor(f, pr.p.ID)
				if time.Since(changed) < grace {
					continue
				}
				res.maxPrefetch[i] = max(res.maxPrefetch[i], st.PrefetchActive)
				if limit := max(1, int(float64(st.MaxConnections)*frac)); st.PrefetchActive > limit {
					t.Fatalf("share %d%%: provider %d holds %d prefetch slots, cap %d", percent, i, st.PrefetchActive, limit)
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
		res.live = liveDone.Load() - live0
		results = append(results, res)
	}
	// Refusals of redials after a canceled request are server teardown: the
	// pool retries them and keeps its configured size.
	var teardowns int64
	for i, pr := range provs {
		st := statsFor(f, pr.p.ID)
		if st.LimitRefusals != 0 || st.LimitLearned || st.MaxConnections != pr.conns {
			t.Fatalf("provider %d: %d refusals taken as a limit (%d sockets refused), max connections %d of %d",
				i, st.LimitRefusals, pr.s.Stats().Rejected, st.MaxConnections, pr.conns)
		}
		t.Logf("provider %d: %d sockets opened, %d redials refused during teardown, retried", i, pr.s.Stats().Accepted, st.TeardownRefusals)
		teardowns += st.TeardownRefusals
	}
	if teardowns == 0 {
		t.Fatal("no redial was refused during teardown; the seeks proved nothing")
	}
	if canceled.Load() == 0 {
		t.Fatal("no background request was canceled mid-article; the seeks proved nothing")
	}
	t.Logf("%d background requests canceled mid-article", canceled.Load())
	cancel()
	wg.Wait()

	if err, _ := liveErr.Load().(error); err != nil {
		t.Fatalf("a viewer's read failed: %v", err)
	}
	for i, pr := range provs {
		st := pr.s.Stats()
		if st.MaxActive > pr.conns {
			t.Fatalf("provider %d: %d sockets at most, limit %d", i, st.MaxActive, pr.conns)
		}
	}
	for _, r := range results {
		if r.live == 0 {
			t.Fatalf("share %d%%: no viewer read was served", r.percent)
		}
		t.Logf("share %d%%: max prefetch slots %v, viewer reads %d", r.percent, r.maxPrefetch, r.live)
	}
	// The cap moved both ways: 25% holds the first provider to 2 of 8
	// (checked above), while 90% admits more than 50% did (4 of 8).
	if low, high := results[0].maxPrefetch[0], results[2].maxPrefetch[0]; high <= low {
		t.Fatalf("raising the share to 90%% admitted %d prefetch slots, no more than %d at 50%%", high, low)
	}
}
