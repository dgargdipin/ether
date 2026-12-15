package resolver

import (
	"context"
	"fmt"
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
		entry := svc.verified[small.ID]
		entry.at = svc.now().Add(-6 * time.Minute)
		svc.verified[small.ID] = entry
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

func TestChannelReadyUsenetSourceOrder(t *testing.T) {
	ctx := context.Background()
	title := matrixTitle()
	caps := webCaps()
	caps.BroadcastBitrateKbps = 6000
	caps.MaxBitrateKbps = 6000

	makeTorrent := func(id string) core.Release {
		r := rel(id, "The.Signal.1999.1080p.BluRay.H.264-TORRENT", 3200)
		r.Protocol = core.ProtocolTorrent
		r.InfoHash = hashA
		r.DebridCached = []string{"realdebrid"}
		return r
	}
	makeUsenet := func(id string) core.Release {
		// Lower quality tier (720p vs 1080p BluRay) so Usenet only wins when Usenet-first is honored.
		r := rel(id, "The.Signal.1999.720p.WEB-DL.H.264-USENET", 2400)
		r.Protocol = core.ProtocolUsenet
		return r
	}
	makeLocal := func(id string) core.Release {
		r := rel(id, "The.Signal.1999.720p.WEB-DL.H.264-LOCAL", 2400)
		r.Protocol = "direct"
		r.GUID = "local-file:1"
		r.NZBURL = ""
		return r
	}
	newSvc := func(alwaysFirst bool) *Service {
		cfg := testCfg()
		cfg.Resolver.SourcePreference = PreferUsenet
		cfg.Resolver.SourceAlwaysFirst = alwaysFirst
		svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
		svc.SetSourceSignals(cachedSet{hashA: true})
		return svc
	}

	t.Run("Usenet first prefers verified Usenet over higher-ranked cached torrent even past 32 torrents", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		var cached []core.Release
		for i := range 35 {
			tr := makeTorrent(fmt.Sprintf("torrent-%d", i))
			svc.markVerified(ctx, tr.ID)
			cached = append(cached, tr)
		}
		usenet := makeUsenet("usenet-1")
		svc.markVerified(ctx, usenet.ID)
		cached = append(cached, usenet)
		svc.rememberSearchResults(searchRequestFor(title), cached)

		got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps})
		if !ok || got.ID != usenet.ID {
			t.Fatalf("got (%s, %v), want (%s, true)", got.ID, ok, usenet.ID)
		}
	})

	t.Run("Usenet first defers to Resolve when viable unverified Usenet exists", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		torrent := makeTorrent("torrent-1")
		usenet := makeUsenet("usenet-unverified")
		svc.markVerified(ctx, torrent.ID)
		svc.rememberSearchResults(searchRequestFor(title), []core.Release{torrent, usenet})

		if got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps}); ok {
			t.Fatalf("got (%s, true), want false so Resolve tries unverified Usenet first", got.ID)
		}
	})

	t.Run("Usenet first falls back to cached torrent when no viable Usenet exists and ResolveReadyChannel opens it", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		torrent := makeTorrent("torrent-1")
		heavyUsenet := rel("usenet-remux", "The.Signal.1999.1080p.BluRay.REMUX.H.264-GRP", 39000)
		heavyUsenet.Protocol = core.ProtocolUsenet
		svc.markVerified(ctx, torrent.ID)
		svc.rememberSearchResults(searchRequestFor(title), []core.Release{heavyUsenet, torrent})

		got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps})
		if !ok || got.ID != torrent.ID {
			t.Fatalf("got (%s, %v), want (%s, true)", got.ID, ok, torrent.ID)
		}
		res, err := svc.ResolveReadyChannel(ctx, core.ResolveRequest{Title: title, Client: caps, Prefer: got.ID})
		if err != nil || res == nil || res.Release.ID != torrent.ID {
			t.Fatalf("ResolveReadyChannel = (%v, %v), want %s", res, err, torrent.ID)
		}
	})

	t.Run("Always Usenet never falls back to cached torrent", func(t *testing.T) {
		svc := newSvc(true)
		defer svc.Close()
		torrent := makeTorrent("torrent-1")
		svc.markVerified(ctx, torrent.ID)
		sreq := searchRequestFor(title)
		sreq.UsenetOnly = true
		svc.rememberSearchResults(sreq, []core.Release{torrent})
		if _, err := svc.Pin(ctx, title.Key, title.Title, torrent, "strict torrent"); err != nil {
			t.Fatal(err)
		}

		if got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps}); ok {
			t.Fatalf("got (%s, true), want false under Always Usenet", got.ID)
		}
	})

	t.Run("strict and preferred owner pins win under Usenet first", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		torrent := makeTorrent("torrent-pin")
		usenet := makeUsenet("usenet-1")
		svc.markVerified(ctx, usenet.ID)
		svc.rememberSearchResults(searchRequestFor(title), []core.Release{usenet, torrent})

		if _, err := svc.Pin(ctx, title.Key, title.Title, torrent, "strict"); err != nil {
			t.Fatal(err)
		}
		// Unverified strict pin must not fall back to verified Usenet.
		if got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps}); ok {
			t.Fatalf("unverified strict pin fell back to %s", got.ID)
		}
		// Verified strict pin wins over verified Usenet.
		svc.markVerified(ctx, torrent.ID)
		got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps})
		if !ok || got.ID != torrent.ID {
			t.Fatalf("strict pin got (%s, %v), want (%s, true)", got.ID, ok, torrent.ID)
		}

		// Preferred pin wins when ready, and falls back to Usenet when excluded.
		if _, err := svc.PinWithFallback(ctx, title.Key, title.Title, torrent, "preferred", true); err != nil {
			t.Fatal(err)
		}
		svc.markVerified(ctx, torrent.ID)
		got, ok = svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps})
		if !ok || got.ID != torrent.ID {
			t.Fatalf("preferred pin got (%s, %v), want (%s, true)", got.ID, ok, torrent.ID)
		}
		got, ok = svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps, Exclude: []string{torrent.ID}})
		if !ok || got.ID != usenet.ID {
			t.Fatalf("excluded preferred pin got (%s, %v), want (%s, true)", got.ID, ok, usenet.ID)
		}
	})

	t.Run("saved viewer version choice wins over Usenet under Usenet first", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		torrent := makeTorrent("torrent-choice")
		usenet := makeUsenet("usenet-1")
		svc.markVerified(ctx, torrent.ID)
		svc.markVerified(ctx, usenet.ID)
		svc.rememberSearchResults(searchRequestFor(title), []core.Release{usenet, torrent})
		if err := svc.RecordViewerChoice(ctx, 7, title, torrent.ID, torrent, nil); err != nil {
			t.Fatal(err)
		}

		got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, User: &core.User{ID: 7}, Client: caps})
		if !ok || got.ID != torrent.ID {
			t.Fatalf("got (%s, %v), want (%s, true)", got.ID, ok, torrent.ID)
		}
	})

	t.Run("LocalFirst keeps verified local release ahead of Usenet", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		local := makeLocal("local-1")
		usenet := makeUsenet("usenet-1")
		svc.markVerified(ctx, local.ID)
		svc.markVerified(ctx, usenet.ID)
		svc.rememberSearchResults(searchRequestFor(title), []core.Release{usenet, local})

		got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps})
		if !ok || got.ID != local.ID {
			t.Fatalf("got (%s, %v), want (%s, true)", got.ID, ok, local.ID)
		}
	})

	t.Run("ReadyRememberedChannelRelease matches Usenet-first resume rules", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		torrent := makeTorrent("torrent-rem")
		usenet := makeUsenet("usenet-rem")
		local := makeLocal("local-rem")
		svc.markVerified(ctx, torrent.ID)
		svc.markVerified(ctx, usenet.ID)
		svc.markVerified(ctx, local.ID)

		req := core.ResolveRequest{Title: title, User: &core.User{ID: 7}, Client: caps}
		if got, ok := svc.ReadyRememberedChannelRelease(ctx, req, torrent); ok {
			t.Fatalf("remembered torrent admitted under Usenet first: %s", got.ID)
		}
		if got, ok := svc.ReadyRememberedChannelRelease(ctx, req, usenet); !ok || got.ID != usenet.ID {
			t.Fatalf("remembered usenet = (%s, %v), want (%s, true)", got.ID, ok, usenet.ID)
		}
		if got, ok := svc.ReadyRememberedChannelRelease(ctx, req, local); !ok || got.ID != local.ID {
			t.Fatalf("remembered local = (%s, %v), want (%s, true)", got.ID, ok, local.ID)
		}
		if err := svc.RecordViewerChoice(ctx, 7, title, torrent.ID, torrent, nil); err != nil {
			t.Fatal(err)
		}
		if got, ok := svc.ReadyRememberedChannelRelease(ctx, req, torrent); !ok || got.ID != torrent.ID {
			t.Fatalf("remembered viewer-choice torrent = (%s, %v), want (%s, true)", got.ID, ok, torrent.ID)
		}
	})
}
