package usenet

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// statLog records which message-ids a server was asked to STAT.
type statLog struct {
	mu   sync.Mutex
	seen map[string]bool
}

func watchStats(s *nntptest.Server) *statLog {
	l := &statLog{seen: map[string]bool{}}
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" {
			l.mu.Lock()
			l.seen[arg] = true
			l.mu.Unlock()
		}
		return nntptest.Fault{}
	})
	return l
}

func (l *statLog) asked(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seen[id]
}

func (l *statLog) used() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen) > 0
}

func tierProvider(s *nntptest.Server, id string, prio int, backbone string, backfill bool) config.UsenetProvider {
	p := s.Provider(id, 4)
	p.Priority = prio
	p.Backbone = backbone
	p.Backfill = backfill
	return p
}

func statIDs(prefix string, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%s-%03d@x", prefix, i)
	}
	return ids
}

func runStatStream(t *testing.T, f *Fetcher, ids []string) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	err := f.StatStream(context.Background(), ids, func(id string, present bool) bool {
		got[id] = present
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(ids) {
		t.Fatalf("decided %d of %d articles", len(got), len(ids))
	}
	return got
}

// Equal-priority providers split one StatStream call between them, instead of
// pool 0 taking every STAT while its peer sits idle.
func TestStatStreamEqualPriorityPoolsShareChunks(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	ids := statIDs("share", 40)
	for _, id := range ids {
		addSeg(t, a, id, []byte("x"))
		addSeg(t, b, id, []byte("x"))
	}
	la, lb := watchStats(a), watchStats(b)
	f := newFetcher(t, []config.UsenetProvider{
		tierProvider(a, "a", 0, "", false),
		tierProvider(b, "b", 0, "", false),
	}, Options{MinIdle: -1})

	got := runStatStream(t, f, ids)
	for _, id := range ids {
		if !got[id] {
			t.Fatalf("%s reported missing", id)
		}
	}
	if !la.used() || !lb.used() {
		t.Fatal("both providers should receive STATs")
	}
}

// Same-backbone peers share STAT load but never re-check each other's 430s:
// misses fall straight to the backfill provider.
func TestStatStreamSameBackbonePeersShareLoadAndSkipRecheck(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	block := nntptest.Start(t, nntptest.Options{})
	ids := statIDs("sb", 30)
	for _, id := range ids {
		addSeg(t, block, id, []byte("x")) // primaries lack everything
	}
	la, lb, lblock := watchStats(a), watchStats(b), watchStats(block)
	f := newFetcher(t, []config.UsenetProvider{
		tierProvider(a, "a", 0, "omicron", false),
		tierProvider(b, "b", 0, "omicron", false),
		tierProvider(block, "block", 1, "", true),
	}, Options{MinIdle: -1})

	got := runStatStream(t, f, ids)
	for _, id := range ids {
		if !got[id] {
			t.Fatalf("%s not found on backfill", id)
		}
	}
	if !la.used() || !lb.used() {
		t.Fatal("both primaries should receive STATs")
	}
	for _, id := range ids {
		if la.asked(id) == lb.asked(id) {
			t.Fatalf("%s should be checked by one same-backbone peer", id)
		}
		if !lblock.asked(id) {
			t.Fatalf("%s should reach backfill", id)
		}
	}
}

// Different-backbone peers share load and cross-check each other's 430s
// before anything falls to backfill.
func TestStatStreamDifferentBackbonePeersCrossCheck(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	lower := nntptest.Start(t, nntptest.Options{})
	block := nntptest.Start(t, nntptest.Options{})
	ids := statIDs("db", 30)
	onlyA, onlyB := map[string]bool{}, map[string]bool{}
	for i, id := range ids {
		switch i % 4 {
		case 0:
			addSeg(t, a, id, []byte("x"))
			onlyA[id] = true
		case 1:
			addSeg(t, b, id, []byte("x"))
			onlyB[id] = true
		case 2:
			addSeg(t, lower, id, []byte("x"))
		default:
			addSeg(t, block, id, []byte("x"))
		}
	}
	la, lb := watchStats(a), watchStats(b)
	llower, lblock := watchStats(lower), watchStats(block)
	f := newFetcher(t, []config.UsenetProvider{
		tierProvider(a, "a", 0, "omicron", false),
		tierProvider(b, "b", 0, "abavia", false),
		tierProvider(lower, "lower", 1, "", false),
		tierProvider(block, "block", 2, "", true),
	}, Options{MinIdle: -1})

	got := runStatStream(t, f, ids)
	for _, id := range ids {
		if !got[id] {
			t.Fatalf("%s reported missing", id)
		}
	}
	for i, id := range ids {
		if onlyA[id] || onlyB[id] {
			if llower.asked(id) || lblock.asked(id) {
				t.Fatalf("%s found on a top-tier primary but a later tier was asked", id)
			}
			continue
		}
		if !la.asked(id) || !lb.asked(id) || !llower.asked(id) {
			t.Fatalf("%s should be checked by both peers before reaching the lower tier", id)
		}
		if lblock.asked(id) != (i%4 == 3) {
			t.Fatalf("%s should reach backfill only after the lower tier misses", id)
		}
	}
	if !la.used() || !lb.used() {
		t.Fatal("both primaries should receive STATs")
	}
}

// A final miss is still reported as missing once no provider is left, and not
// before the cross-check peers have answered.
func TestStatStreamMissReportedAfterAllBackbonesAsked(t *testing.T) {
	for _, name := range []string{"", " Unknown "} {
		t.Run(fmt.Sprintf("backbone=%q", name), func(t *testing.T) {
			a := nntptest.Start(t, nntptest.Options{})
			b := nntptest.Start(t, nntptest.Options{})
			ids := statIDs("gone", 12)
			la, lb := watchStats(a), watchStats(b)
			f := newFetcher(t, []config.UsenetProvider{
				tierProvider(a, "a", 0, name, false),
				tierProvider(b, "b", 0, name, false),
			}, Options{MinIdle: -1})
			got := runStatStream(t, f, ids)
			for _, id := range ids {
				if got[id] {
					t.Fatalf("%s reported present", id)
				}
				if !la.asked(id) || !lb.asked(id) {
					t.Fatalf("%s should be checked by both providers with unknown backbones", id)
				}
			}
		})
	}
}

// Returning false cancels the other provider even while its STAT has no reply.
func TestStatStreamEarlyStopCancelsAllTierPools(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	ids := statIDs("stop", 12)
	for _, id := range ids {
		addSeg(t, a, id, []byte("x"))
	}
	bStarted := make(chan struct{})
	releaseB := make(chan struct{})
	defer close(releaseB)
	var started sync.Once
	b.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "STAT" {
			started.Do(func() { close(bStarted) })
			<-releaseB
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{
		tierProvider(a, "a", 0, "", false),
		tierProvider(b, "b", 0, "", false),
	}, Options{MinIdle: -1})
	stopped := false
	err := f.StatStream(context.Background(), ids, func(string, bool) bool {
		if stopped {
			t.Error("callback invoked after returning false")
		}
		<-bStarted
		stopped = true
		return false
	})
	if err != nil {
		t.Fatal(err)
	}
	if !stopped {
		t.Fatal("no callback received")
	}
	for _, p := range f.pools {
		if inUse := p.sem.stats().InUse; inUse != 0 {
			t.Errorf("%s still holds %d slots after cancellation", p.key, inUse)
		}
	}
}
