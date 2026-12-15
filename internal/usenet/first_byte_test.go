package usenet

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

// A body whose first line arrives at once and whose rest stalls reports a
// first-byte time near zero beside a whole-article time over the stall.
func TestStatsFirstBodyByteBesideFetchTime(t *testing.T) {
	const stall = 300 * time.Millisecond
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "slow@test", make([]byte, 64<<10))
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "BODY" {
			return nntptest.Fault{BodyDelay: stall}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{})
	if _, err := f.Body(context.Background(), "slow@test", nil, core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	st := statsFor(f, "p")
	if st.AvgFetchTime < stall {
		t.Fatalf("whole fetch %v, want at least %v", st.AvgFetchTime, stall)
	}
	if n := firstByteSamples(f); n != 1 || st.AvgFirstByteTime < 0 || st.AvgFirstByteTime >= stall/2 {
		t.Fatalf("first body byte %v over %d samples, want one sample well under %v", st.AvgFirstByteTime, n, stall)
	}
}

// Pipelined replies wait behind their predecessors' transfers, so only an
// unpipelined BODY counts toward the first-byte time.
func TestStatsFirstBodyByteIgnoresPipelinedReplies(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	ids := []string{"a@test", "b@test", "c@test"}
	for _, id := range ids {
		addSeg(t, s, id, make([]byte, 4<<10))
	}
	p := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{}).pools[0]
	c, err := p.get(context.Background(), core.PriorityReadahead)
	if err != nil {
		t.Fatal(err)
	}
	batch := make([]*bodyFlight, len(ids))
	for i, id := range ids {
		ctx, cancel := context.WithCancelCause(context.Background())
		t.Cleanup(func() { cancel(nil) })
		if err := p.bodyAdmission.Acquire(ctx, core.PriorityReadahead); err != nil {
			t.Fatal(err)
		}
		batch[i] = &bodyFlight{key: bodyKey{id: id, prio: core.PriorityReadahead}, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	}
	p.runBodyBatch(c, batch, core.PriorityReadahead)
	for _, f := range batch {
		if f.err != nil {
			t.Fatal(f.err)
		}
	}
	if st := p.stats(); st.AvgFirstByteTime != 0 || st.Articles != int64(len(ids)) {
		t.Fatalf("pipelined batch recorded first byte %v over %d articles", st.AvgFirstByteTime, st.Articles)
	}
}

// The time counts until body data starts arriving, not until the first line
// is complete: a stall after the first byte belongs to the transfer.
func TestStatsFirstBodyByteIsFirstDataNotFirstLine(t *testing.T) {
	const stall = 300 * time.Millisecond
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "slow@test", make([]byte, 64<<10))
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "BODY" {
			return nntptest.Fault{BodyDelay: stall, BodyCut: 1}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{})
	if _, err := f.Body(context.Background(), "slow@test", nil, core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	if st, n := statsFor(f, "p"), firstByteSamples(f); n != 1 || st.AvgFirstByteTime < 0 || st.AvgFirstByteTime >= stall/2 {
		t.Fatalf("first body byte %v over %d samples, want one sample well under %v", st.AvgFirstByteTime, n, stall)
	}
}

// A hedge is chosen or dropped after it decodes, so it never counts.
func TestStatsFirstBodyByteLeavesOutHedges(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "h@test", make([]byte, 4<<10))
	p := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{}).pools[0]
	if err := p.sem.Acquire(context.Background(), core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.hedgeBody(context.Background(), "h@test", nil); err != nil {
		t.Fatal(err)
	}
	if st := p.stats(); st.AvgFirstByteTime != 0 {
		t.Fatalf("hedge recorded first byte %v", st.AvgFirstByteTime)
	}
}

// Peeking for the first body byte must not swallow a read error: a body
// that starts only after the idle window has run out fails, as it does
// without the peek, instead of getting a second window from the decoder.
func TestFirstBodyBytePeekKeepsReadError(t *testing.T) {
	const idle = 150 * time.Millisecond
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "late@test", make([]byte, 4<<10))
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "BODY" {
			return nntptest.Fault{BodyDelay: idle * 3 / 2, BodyCut: -1}
		}
		return nntptest.Fault{}
	})
	p := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{IdleReadTimeout: idle}).pools[0]
	c, err := p.get(context.Background(), core.PriorityLive)
	if err != nil {
		t.Fatal(err)
	}
	var got error
	delivered := false
	c.bodyPipeline(context.Background(), []string{"late@test"}, nil, func(_ int, _ *yenc.Part, err error) {
		delivered, got = true, err
	})
	if !delivered || got == nil {
		t.Fatalf("body after the idle window: delivered %v, err %v; want a read error", delivered, got)
	}
	if st := p.stats(); st.AvgFirstByteTime != 0 {
		t.Fatalf("failed body recorded first byte %v", st.AvgFirstByteTime)
	}
}

// firstByteSamples reports how many first-byte times the pool recorded. A
// coarse clock (Windows) can measure a sample as zero, so presence is
// asserted by count rather than by a nonzero average.
func firstByteSamples(f *Fetcher) int64 {
	p := f.pools[0]
	p.latMu.Lock()
	defer p.latMu.Unlock()
	return p.firstByte.n
}
