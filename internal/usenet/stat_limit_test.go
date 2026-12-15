package usenet

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func TestStatLimiterStepDownNeedsRepeatedStalls(t *testing.T) {
	now := time.Unix(1000, 0)
	l := &statLimiter{now: func() time.Time { return now }}
	for i, want := range []int{64, 64, 16, 16, 16, 1} {
		if i == 1 {
			now = now.Add(statStallWindow)
		}
		if _, got := l.finish(l.begin(16), false, true); got != want {
			t.Fatalf("stall %d: limit = %d, want %d", i+1, got, want)
		}
	}
}

func TestStatLimiterRecoversAfterCooldown(t *testing.T) {
	now := time.Unix(1000, 0)
	l := &statLimiter{now: func() time.Time { return now }, learned: 1, changedAt: now}
	if batch := l.begin(16); batch.probe || batch.limit != 1 {
		t.Fatalf("before cooldown: %+v", batch)
	}
	now = now.Add(statRecoveryCooldown)
	if batch := l.begin(1); batch.probe {
		t.Fatalf("one STAT cannot prove a pipeline: %+v", batch)
	}
	probe := l.begin(16)
	if !probe.probe || probe.limit != 16 {
		t.Fatalf("after cooldown: %+v", probe)
	}
	if other := l.begin(16); other.probe || other.limit != 1 {
		t.Fatalf("another batch ran at the unproven limit: %+v", other)
	}
	if _, got := l.finish(probe, false, true); got != 1 {
		t.Fatalf("failed probe left limit at %d", got)
	}
	if next := l.begin(16); next.probe {
		t.Fatalf("failed probe did not restart cooldown: %+v", next)
	}

	for _, want := range []int{16, 64} {
		now = now.Add(statRecoveryCooldown)
		probe := l.begin(16)
		old := l.begin(16)
		if !probe.probe || probe.limit != want {
			t.Fatalf("probe = %+v, want limit %d", probe, want)
		}
		if _, got := l.finish(probe, true, false); got != want {
			t.Fatalf("clean probe left limit at %d, want %d", got, want)
		}
		// An older generation's stalls must not undo the successful probe.
		for range statStallsToSequential {
			if _, got := l.finish(old, false, true); got != want {
				t.Fatalf("stale stall changed limit to %d, want %d", got, want)
			}
		}
	}
}

func TestStatManyRecoversPipelineLimitAfterCooldown(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 8)
	for i := range ids {
		ids[i] = fmt.Sprintf("rec-%02d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{MinIdle: -1})
	p := f.pools[0]
	now := time.Unix(1000, 0)
	p.statLimiter.now = func() time.Time { return now }
	p.statLimiter.learned = 1
	p.statLimiter.changedAt = now

	if _, err := p.statMany(context.Background(), ids); err != nil {
		t.Fatal(err)
	}
	if got := p.statLimiter.limit(); got != 1 {
		t.Fatalf("limit changed before cooldown: %d", got)
	}
	now = now.Add(statRecoveryCooldown)
	if _, err := p.statMany(context.Background(), ids); err != nil {
		t.Fatal(err)
	}
	if got := p.statLimiter.limit(); got != 16 {
		t.Fatalf("limit after cooldown = %d, want 16", got)
	}
}

func TestStatSequentialHoldsOneConnectionForChunk(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 25)
	for i := range ids {
		ids[i] = fmt.Sprintf("seq-%02d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{MinIdle: -1})
	p := f.pools[0]
	p.statLimiter.learned = 1
	addSeg(t, s, "live@x", []byte("body"))
	first, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && arg == ids[0] {
			close(first)
			<-release
		}
		return nntptest.Fault{}
	})
	ctx := core.WithBackgroundBudget(t.Context(), func(context.Context, string, string, int64) error { return nil })
	done := make(chan error, 1)
	go func() {
		got, err := p.statMany(ctx, ids)
		if err == nil && len(got) != len(ids) {
			err = fmt.Errorf("statMany returned %d of %d results", len(got), len(ids))
		}
		done <- err
	}()
	select {
	case <-first:
	case err := <-done:
		t.Fatalf("sequential STAT returned before the first command: %v", err)
	}
	// Release the fixture even if BODY fails so cleanup can join it.
	body, err := f.Body(t.Context(), "live@x", nil, core.PriorityLive)
	release <- struct{}{}
	if err != nil || string(body) != "body" {
		t.Fatalf("live BODY during sequential STAT = (%q, %v)", body, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if batches := p.statBatches.Load(); batches != 1 {
		t.Fatalf("sequential chunk used %d connection holds, want 1", batches)
	}
}

func TestStatSequentialStopsOnCancel(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 25)
	for i := range ids {
		ids[i] = fmt.Sprintf("can-%02d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{MinIdle: -1})
	p := f.pools[0]
	p.statLimiter.learned = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stats atomic.Int32
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "STAT" && stats.Add(1) == 3 {
			cancel()
		}
		return nntptest.Fault{}
	})
	_, err := p.statMany(ctx, ids)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("statMany err = %v, want context.Canceled", err)
	}
	if n := stats.Load(); n > 5 {
		t.Fatalf("%d STATs sent after cancellation, want it to stop promptly", n)
	}
}
