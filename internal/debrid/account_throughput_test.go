package debrid

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type timedRangeBody struct {
	*bytes.Reader
	clock  *testClock
	cancel context.CancelFunc
}

func (b timedRangeBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.clock.add(time.Duration(n) * time.Microsecond)
	if b.Len() == 0 && b.cancel != nil {
		b.cancel()
	}
	return n, err
}

type timedBlockCache struct {
	*memCache
	clock *testClock
}

func (c timedBlockCache) Put(id string, block int, data []byte) error {
	c.clock.add(time.Second)
	return c.memCache.Put(id, block, data)
}

func TestAccountThroughputSamplesSustainedPlaybackBodyOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   fetchMode
		size   int
		caller func(context.Context) context.Context
		cancel bool
		want   float64
	}{
		{name: "playback", mode: fetchUrgent, size: 2 << 20, want: 1e6},
		{name: "read ahead", mode: fetchReadAhead, size: 2 << 20, want: 1e6},
		{name: "short demand", mode: fetchUrgent, size: 512 << 10},
		{name: "metadata", mode: fetchMetadata, size: 2 << 20},
		{name: "prefetch", mode: fetchPrefetch, size: 2 << 20},
		{name: "health check", mode: fetchDurable, size: 2 << 20},
		{name: "probe", mode: fetchUrgent, size: 2 << 20, caller: core.WithPlaybackProbe},
		{name: "analysis", mode: fetchUrgent, size: 2 << 20, caller: core.WithBackgroundAnalysis},
		{name: "speculative", mode: fetchReadAhead, size: 2 << 20, caller: core.WithUnattendedSearch},
		{name: "cancelled", mode: fetchUrgent, size: 2 << 20, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newEngineRig(t, tc.size, -1)
			clock := newClock()
			r.eng.now = clock.now
			r.eng.cache = timedBlockCache{r.cache, clock}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			caller := ctx
			if tc.caller != nil {
				caller = tc.caller(ctx)
			}

			r.eng.hc = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				clock.add(10 * time.Second) // connection and response headers
				body := timedRangeBody{Reader: bytes.NewReader(r.media.data), clock: clock}
				if tc.cancel {
					body.cancel = cancel
				}
				return &http.Response{
					StatusCode: http.StatusPartialContent, ContentLength: int64(tc.size),
					Body: io.NopCloser(body), Request: req,
				}, nil
			})}
			src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			f := src.(*httpSource).f
			f.playback.Add(1)
			defer f.playback.Add(-1)
			flights := make([]*blockFlight, tc.size/testBlock)
			for i := range flights {
				flights[i] = &blockFlight{done: make(chan struct{})}
			}
			// fetchRun drops published flights from the slice it is given.
			f.fetchRun(withAccountSample(ctx, caller), 0, slices.Clone(flights), tc.mode, false)
			for _, fl := range flights {
				if fl.err != nil || len(fl.data) != testBlock {
					t.Fatalf("range failed: bytes=%d err=%v", len(fl.data), fl.err)
				}
			}
			if got := NewIndexer(nil, r.svc).RecentSourceThroughput(r.rel); math.Abs(got-tc.want) > 0.001 {
				t.Fatalf("account throughput = %g B/s, want %g", got, tc.want)
			}
		})
	}
}

func TestAccountThroughputPeakExpiryAndOverride(t *testing.T) {
	h := newHarness(t, testBlock, "realdebrid", "torbox")
	clock := newClock()
	h.svc.now = clock.now
	x := NewIndexer(nil, h.svc)
	r := torrentRelease("torrent")
	r.DebridCached = []string{"realdebrid"}
	const size = 4 << 20
	h.svc.recordStream("realdebrid-0", 0, 0, size, 100*time.Millisecond)
	want := float64(size-1) * 10
	clock.add(time.Minute)
	h.svc.recordStream("realdebrid-0", 0, 0, size, time.Second)
	if got := x.RecentSourceThroughput(r); got != want {
		t.Fatalf("slower run dragged down peak: got %g, want %g", got, want)
	}
	clock.add(time.Minute + time.Second)
	if got := x.RecentSourceThroughput(r); got != 0 {
		t.Fatalf("slower run kept stale peak alive: got %g", got)
	}

	cfg := h.svc.Config()
	cfg.Providers[0].ThroughputMbps = 100
	cfg.Providers[1].ThroughputMbps = 200
	h.svc.UpdateConfig(cfg)
	if got := x.RecentSourceThroughput(r); got != 12_500_000 {
		t.Fatalf("configured rate for cached account = %g B/s", got)
	}
	r.DebridCached = nil
	if got := x.RecentSourceThroughput(r); got != 25_000_000 {
		t.Fatalf("best configured rate = %g B/s", got)
	}
	cfg.Providers[0].ThroughputMbps = 0
	h.svc.UpdateConfig(cfg)
	if got := x.RecentSourceThroughput(r); got != 0 {
		t.Fatalf("unmeasured eligible account should leave throughput unknown, got %g", got)
	}
}
