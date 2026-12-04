package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Broadcast selection must never promote a verified REMUX above a source
// that can actually feed the clock; throughput never relaxes the envelope.
func TestChannelSourceAdmission(t *testing.T) {
	idx := &accountThroughputIndexer{rate: 100_000}
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{Now: func() time.Time { return now }})
	defer svc.Close()
	title := matrixTitle()
	caps := webCaps()
	caps.BroadcastBitrateKbps = 6000
	caps.MaxBitrateKbps = 6000
	small := rel("small", "The.Signal.1999.1080p.WEB-DL.H.264-GRP", 3000)
	small.Protocol = core.ProtocolTorrent
	heavy := rel("remux", "The.Signal.1999.1080p.BluRay.REMUX.H.264-GRP", 39000)
	if !svc.ChannelSourceAllowed(small, caps, title) || svc.ChannelSourceAllowed(heavy, caps, title) {
		t.Fatal("passive account estimate changed the rendition envelope")
	}
	for range 3 {
		svc.ObserveSourceDelivery(small, 100_000)
		now = now.Add(3 * time.Second)
	}
	if !svc.ChannelSourceAllowed(small, caps, title) {
		t.Fatal("demand-limited release reads rejected a broadcast input")
	}
	idx.rate = 10_000_000
	if svc.ChannelSourceAllowed(heavy, caps, title) {
		t.Fatal("measured headroom admitted a forbidden remux")
	}
	svc.ObserveSourceStall(small, 100_000)
	if svc.ChannelSourceAllowed(small, caps, title) {
		t.Fatal("small source with a recent stall was admitted")
	}
	now = now.Add(3 * time.Minute)
	if !svc.ChannelSourceAllowed(small, caps, title) {
		t.Fatal("stale delivery poisoned selection")
	}

	t.Run("substitution requires fresh verified budget-fitting cached source", func(t *testing.T) {
		idx := &fakeIndexer{}
		svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
		ctx := context.Background()
		small.InfoHash = "cached-film"
		small.DebridCached = []string{"torbox"}
		svc.rememberSearchResults(searchRequestFor(title), []core.Release{heavy, small})
		req := core.ResolveRequest{Title: title, Client: caps}
		if _, ok := svc.ReadyChannelRelease(ctx, req); ok {
			t.Fatal("unverified source marked ready")
		}
		svc.markVerified(ctx, small.ID)
		svc.markVerified(ctx, heavy.ID)
		got, ok := svc.ReadyChannelRelease(ctx, req)
		if !ok || got.ID != small.ID {
			t.Fatalf("ready source=%s ok=%v", got.ID, ok)
		}
		svc.verified[small.ID] = svc.now().Add(-6 * time.Minute)
		if _, ok := svc.ReadyChannelRelease(ctx, req); ok {
			t.Fatal("stale health evidence admitted substitute")
		}
		svc.markVerified(ctx, small.ID)
		req.Prefer = small.ID
		if _, err := svc.ResolveReadyChannel(ctx, req); err != nil {
			t.Fatal(err)
		}
		if idx.searches.Load() != 0 {
			t.Fatal("substitution spent discovery API calls")
		}
	})
}
