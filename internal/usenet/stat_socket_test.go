package usenet

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func TestStatRetriesOneStalledSocketWithoutProviderOutage(t *testing.T) {
	for _, test := range []struct {
		name string
		ids  []string
		at   string
	}{
		{"single STAT", []string{"a@x"}, "a@x"},
		{"first pipeline reply", []string{"a@x", "b@x", "c@x"}, "a@x"},
		{"later pipeline reply", []string{"a@x", "b@x", "c@x"}, "b@x"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := nntptest.Start(t, nntptest.Options{Pipe: true})
				for _, id := range test.ids {
					addSeg(t, s, id, []byte("data"))
				}
				f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 8)}, Options{
					DialContext: s.Dial, MinIdle: -1, KeepAlive: -1,
					CommandTimeout: time.Second, BackoffMin: time.Minute,
					FailThreshold: 1, Retries: -1,
				})
				if err := f.Warm(t.Context(), 4); err != nil {
					t.Fatal(err)
				}
				p := f.pools[0]
				dials := p.dials.Load()
				var outages atomic.Int32
				p.brk.onTransition = func(_, now string, _, _ time.Duration, _ error) {
					if now == StateBackoff {
						outages.Add(1)
					}
				}
				var once atomic.Bool
				s.SetFault(func(cmd, id string) nntptest.Fault {
					if cmd == "STAT" && id == test.at && once.CompareAndSwap(false, true) {
						return nntptest.Fault{Delay: time.Minute}
					}
					return nntptest.Fault{}
				})
				if len(test.ids) == 1 {
					if present, err := f.Stat(t.Context(), test.ids[0]); err != nil || !present {
						t.Fatalf("STAT on a healthy sibling = %v, %v", present, err)
					}
				} else {
					results, err := p.statMany(t.Context(), test.ids)
					if err != nil {
						t.Fatal(err)
					}
					for _, id := range test.ids {
						if !results[id] {
							t.Fatalf("result for %s missing: %v", id, results)
						}
					}
				}
				if !once.Load() || outages.Load() != 0 || stateOf(p) != StateOK || p.dials.Load() != dials {
					t.Fatalf("fault=%v outages=%d state=%s dials=%d want=%d",
						once.Load(), outages.Load(), stateOf(p), p.dials.Load(), dials)
				}
				if got := p.establishedCount(); got != int(dials)-1 {
					t.Fatalf("pool kept %d sockets after the stall, want %d healthy siblings", got, dials-1)
				}
				if got := p.statLimiter.limit(); got != defaultStatPipelineLimit {
					t.Fatalf("one failed socket changed STAT limit to %d", got)
				}
			})
		})
	}
}

func TestStatDeadlineStartsOnAcquisitionAndRenewsPerReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{Pipe: true})
		s.SetFault(func(cmd, _ string) nntptest.Fault {
			if cmd == "STAT" {
				return nntptest.Fault{Delay: 600 * time.Millisecond}
			}
			return nntptest.Fault{}
		})
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{
			DialContext: s.Dial, MinIdle: -1, KeepAlive: -1, CommandTimeout: time.Second,
		})
		p := f.pools[0]
		ctx := context.Background()
		c, err := p.get(ctx, core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := p.statMany(ctx, []string{"a@x", "b@x", "c@x"})
			done <- err
		}()
		synctest.Wait()
		time.Sleep(3 * time.Second)
		p.put(c, core.PriorityLive)
		if err := <-done; err != nil {
			t.Fatalf("STAT queue or preceding replies spent a later reply's deadline: %v", err)
		}
		if got := s.Stats().Commands["STAT"]; got != 3 {
			t.Fatalf("STAT commands = %d, want 3 without retry", got)
		}
	})
}
