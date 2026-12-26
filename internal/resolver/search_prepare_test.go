package resolver

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type pipelinedIndexer struct {
	fakeIndexer
	first, final []core.Release
	checked      chan struct{}
	finalReady   chan struct{}
	grabs        atomic.Int32
}

type slowTailIndexer struct {
	fakeIndexer
	joined atomic.Bool
}

func TestSearchPreparationIgnoresBatchesAfterClose(t *testing.T) {
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	t.Cleanup(func() { s.Close() })
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), Prefer: core.KindAutoVersionID}
	prep := newSearchPreparation(t.Context(), s, req, searchRequestFor(req.Title), core.QualityProfile{}, "", false)
	prep.close()
	prep.arrived([]core.Release{rel("late", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)})
	if len(prep.all) != 0 {
		t.Fatal("late indexer results still entered the completed play's ranking pipeline")
	}
}

func TestCachedLeaderCanStartForegroundValidationSooner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
		defer s.Close()
		torrent := rel("cached", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)
		torrent.Protocol = core.ProtocolTorrent
		other := rel("other", "The.Signal.1999.720p.BluRay.x264-GROUP", 4000)
		prep := &searchPreparation{svc: s, first: time.Now(), all: []core.Release{torrent, other},
			ranked: []candidate{{rel: torrent, knownCachedHint: true}, {rel: other}}}
		time.Sleep(rankedSourceGrace)
		if got := prep.overdueResults(t.Context()); len(got) != 2 || got[0].ID != torrent.ID {
			t.Fatalf("cached leader should start normal validation with all arrived candidates: %v", got)
		}
		prep.ranked[0], prep.ranked[1] = prep.ranked[1], prep.ranked[0]
		if got := prep.overdueResults(t.Context()); len(got) != 0 {
			t.Fatal("a cached lower-ranked candidate shortened discovery")
		}
		prep.ranked[0], prep.ranked[1] = prep.ranked[1], prep.ranked[0]
		prep.autoSlot = true
		if got := prep.overdueResults(t.Context()); len(got) != 0 {
			t.Fatal("explicit Auto shortened discovery")
		}
	})
}

func TestOptimisticPlayUsesArrivedSourcesWithoutWaitingForTheFleet(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.OptimisticStart = true
	s := New(nil, nil, nil, cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })
	title := matrixTitle()
	prep := newSearchPreparation(t.Context(), s, core.ResolveRequest{Title: title}, searchRequestFor(title), core.QualityProfile{}, "", false)
	t.Cleanup(prep.close)
	source := rel("fast", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)
	prep.arrived([]core.Release{source})
	prep.first = time.Now().Add(-playStartDeadline)
	if ready := prep.readyResults(nil); len(ready) != 0 || len(prep.byID) != 0 {
		t.Fatalf("optimistic discovery started speculative validation: %v", ready)
	}
	if arrived := prep.overdueResults(t.Context()); len(arrived) != 1 || arrived[0].ID != "fast" {
		t.Fatalf("foreground admission did not get the arrived release: %v", arrived)
	}
}

func TestEarlyPlayWaitsForRequestedRelease(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.OptimisticStart = true
	s := New(nil, nil, nil, cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })
	title := matrixTitle()
	prep := newSearchPreparation(t.Context(), s, core.ResolveRequest{Title: title, Prefer: "picked"}, searchRequestFor(title), core.QualityProfile{}, "", false)
	t.Cleanup(prep.close)
	prep.arrived([]core.Release{rel("other", "The.Signal.1999.1080p.BluRay.x264-ONE", 6000)})
	prep.first = time.Now().Add(-playStartDeadline)
	if got := prep.overdueResults(t.Context()); len(got) != 0 {
		t.Fatalf("discovery stopped before the requested release arrived: %v", got)
	}
	prep.arrived([]core.Release{rel("picked", "The.Signal.1999.1080p.BluRay.x264-TWO", 6000)})
	if got := prep.overdueResults(t.Context()); len(got) != 2 {
		t.Fatalf("discovery kept waiting after the requested release arrived: %v", got)
	}
}

func (p *slowTailIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	p.searches.Add(1)
	arrived(p.releases)
	<-ctx.Done() // Represents an indexer whose trailing response never finishes.
	p.joined.Store(true)
	return nil, ctx.Err()
}

func TestUsenetFirstReusesArrivedTorrentAfterOneDiscoveryDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testCfg()
		cfg.Resolver.SourcePreference = PreferUsenet
		cfg.Resolver.SourceAlwaysFirst = false
		releases := routingReleases("The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-TORRENT")
		idx := &slowTailIndexer{fakeIndexer: fakeIndexer{releases: releases[1:]}}
		s := New(idx, fakeHealth{}, nil, cfg, Options{})
		defer s.Close()
		s.SetSourceSignals(cachedSet{hashA: true})

		ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		start := time.Now()
		res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		if err != nil || res == nil || res.Release.ID != "torrent" {
			t.Fatalf("got res=%v err=%v, want the arrived torrent", res, err)
		}
		if got := idx.searches.Load(); got != 1 {
			t.Fatalf("started %d searches, want 1", got)
		}
		if elapsed := time.Since(start); elapsed > playStartDeadline+discoveryWindow {
			t.Fatalf("fallback took %s, want one discovery deadline", elapsed)
		}
	})
}

func TestPlayableCandidateDoesNotWaitForSlowIndexer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := rel("fast", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)
		idx := &slowTailIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{r}}}
		s := New(idx, fakeHealth{}, nil, testCfg(), Options{})
		t.Cleanup(func() { s.Close() })
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		start := time.Now()
		result, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		if err != nil || result.Release.ID != "fast" {
			t.Fatalf("live selection: %v %v", result, err)
		}
		if entry, ok := s.searchEntryFor(searchRequestFor(matrixTitle())); !ok || !entry.incomplete {
			t.Fatal("partial fleet answer was not cached as incomplete")
		}
		if idx.joined.Load() {
			t.Fatal("early start cancelled the remaining indexer search")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if !idx.joined.Load() {
			t.Fatal("search worker escaped service close")
		}
		if got := s.Traces()[0]; len(got.Discovery) != 1 || got.Discovery[0].Path != "live-early" || got.Discovery[0].Count != 1 || got.Limits == nil || got.Limits.ClientMaxHeight != 1080 {
			t.Fatalf("discovery trace: %+v", got)
		}
		t.Logf("playable source selected in %s while the remaining search was blocked", time.Since(start))
	})
}

func TestHealthyPlaybackPreferenceDoesNotWaitForSlowIndexer(t *testing.T) {
	preferred := rel("preferred", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)
	other := rel("other", "The.Signal.1999.720p.BluRay.x264-OTHER", 4000)
	// "picked" is a version the viewer chose (PreferredOnly): Play must not
	// wait for every indexer once the picked release has arrived healthy.
	for _, scenario := range []string{"release", "shown version", "picked"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testCfg()
				cfg.Resolver.AlternativesPerResolution = true
				idx := &slowTailIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{other, preferred}}}
				s := New(idx, fakeHealth{}, nil, cfg, Options{})
				t.Cleanup(func() { _ = s.Close() })
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), Prefer: preferred.ID, PreferredOnly: scenario == "picked"}
				if scenario == "shown version" {
					req.Prefer = (versionSlot{Kind: "tier", Height: 1080}).id()
					ctx = core.WithPlaybackVersionOffer(ctx, req.Prefer, core.VersionOffer{Release: preferred})
				}
				if scenario == "picked" {
					ctx = core.WithExplicitPlay(ctx)
				}
				result, err := s.Resolve(ctx, req)
				if err != nil || !result.MatchesVersion(req.Prefer) || result.Release.ID != preferred.ID {
					t.Fatalf("wanted the preferred release before the slow indexer finished: %+v, %v", result, err)
				}
				if idx.joined.Load() {
					t.Fatal("early start canceled the remaining indexer search")
				}
			})
		})
	}
}

func TestColdSameQualityVersionStartsBeforeSlowIndexer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		auto := rel("auto", "The.Signal.1999.2160p.BluRay.x265-FIRST", 20000)
		alternative := rel("alternative", "The.Signal.1999.2160p.BluRay.x265-SECOND", 19000)
		cfg := testCfg()
		cfg.Quality.Default = "4K"
		cfg.Resolver.SameQualityAlternatives = 1
		idx := &slowTailIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{auto, alternative}}}
		s := New(idx, fakeHealth{}, nil, cfg, Options{})
		t.Cleanup(func() { _ = s.Close() })
		s.SetLocalCacheLookup(func(id string) bool { return id == auto.ID || id == alternative.ID })

		ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), 2*time.Second)
		defer cancel()
		req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), Prefer: (versionSlot{Kind: "alternative"}).id()}
		prep := newSearchPreparation(ctx, s, req, searchRequestFor(req.Title), SelectProfile(cfg.Quality, req.Client, nil), "", false)
		lower := []core.Release{
			rel(auto.ID, "The.Signal.1999.1080p.BluRay.x264-FIRST", 6500),
			rel(alternative.ID, "The.Signal.1999.1080p.BluRay.x264-SECOND", 6000),
		}
		if prep.offerReady != nil && prep.offerReady(lower) {
			t.Fatal("early discovery downgraded an unfilled 4K slot before the search completed")
		}
		result, err := s.Resolve(ctx, req)
		if err != nil || !result.MatchesVersion(req.Prefer) || result.Release.Info.Height != 2160 {
			t.Fatalf("cold same-quality version selection: %+v %v", result, err)
		}
		if trace := s.Traces()[0]; len(trace.Discovery) != 1 || trace.Discovery[0].Path != "live-early" {
			t.Fatalf("version selection waited for the fleet: %+v", trace.Discovery)
		}
		if idx.joined.Load() {
			t.Fatal("early start canceled the remaining indexer search")
		}
	})
}

// A freshly found same-quality version is not known to be cached. Its health
// check runs while the slow indexer is still searching, and Play starts once
// it passes instead of waiting for the whole search.
func TestFreshSameQualityVersionStartsBeforeSlowIndexer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		auto := rel("auto", "The.Signal.1999.2160p.BluRay.x265-FIRST", 20000)
		alternative := rel("alternative", "The.Signal.1999.2160p.BluRay.x265-SECOND", 19000)
		cfg := testCfg()
		cfg.Quality.Default = "4K"
		cfg.Resolver.SameQualityAlternatives = 1
		idx := &slowTailIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{auto, alternative}}}
		s := New(idx, fakeHealth{}, nil, cfg, Options{})
		t.Cleanup(func() { _ = s.Close() })

		ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), 2*time.Second)
		defer cancel()
		req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), Prefer: (versionSlot{Kind: "alternative"}).id(), PreferredOnly: true}
		ctx = core.WithExplicitPlay(ctx)
		result, err := s.Resolve(ctx, req)
		if err != nil || !result.MatchesVersion(req.Prefer) || result.Release.Info.Height != 2160 {
			t.Fatalf("fresh same-quality version selection: %+v %v", result, err)
		}
		if trace := s.Traces()[0]; len(trace.Discovery) != 1 || trace.Discovery[0].Path != "live-early" {
			t.Fatalf("picked version waited for the slow indexer: %+v", trace.Discovery)
		}
		if idx.joined.Load() {
			t.Fatal("early start canceled the remaining indexer search")
		}
	})
}

// An unhealthy fresh offer keeps the complete search.
func TestUnhealthyFreshSlotOfferWaitsForSearch(t *testing.T) {
	cfg := testCfg()
	s := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })
	p := &searchPreparation{ctx: t.Context(), svc: s, byID: map[string]*candidateCheck{}, byIdentity: map[string]*candidateCheck{}, identities: map[string]bool{}, releases: map[string]core.Release{}}
	p.slotCheck = &candidateCheck{done: closedDone, result: validation{healthy: false}}
	p.slotResults = []core.Release{rel("x", "The.Signal.1999.2160p.BluRay.x265-X", 1)}
	if got := p.slotCheckedLocked(); got != nil || !p.slotGaveUp {
		t.Fatalf("failed slot check handed off %v (gave up %v)", got, p.slotGaveUp)
	}
	// With its rechecks spent (TestSlotRecheckAfterFailedOffer covers a
	// new offer before that), a slot that gave up is not checked again.
	p.slotRechecks = maxSlotRechecks
	p.slotOffer = func([]core.Release) (core.Release, bool) {
		t.Fatal("checked again after giving up")
		return core.Release{}, false
	}
	p.startSlotCheckLocked(p.all)
}

func (p *pipelinedIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	arrived(p.first)
	select {
	case <-p.checked:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if p.finalReady != nil {
		// Deliver the final results through the streaming callback before
		// releasing the health check, so the resolver already holds them
		// when the early check passes. Closing finalReady before they were
		// delivered let a loaded runner finish the check first.
		arrived(p.final)
		close(p.finalReady)
	}
	return p.final, nil
}
func (p *pipelinedIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	p.grabs.Add(1)
	return []byte(r.ID), nil
}

type pipelineHealth struct {
	checked    chan struct{}
	finalReady chan struct{}
	calls      atomic.Int32
}

func (h *pipelineHealth) Check(ctx context.Context, nzb []byte) (bool, error) {
	if h.calls.Add(1) == 1 {
		close(h.checked)
		if h.finalReady != nil {
			select {
			case <-h.finalReady:
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
	}
	return true, nil
}

func TestSearchPreparationOverlapsAndReusesHealth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := rel("a", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)
		checked := make(chan struct{})
		idx := &pipelinedIndexer{first: []core.Release{r}, final: []core.Release{r}, checked: checked}
		health := &pipelineHealth{checked: checked}
		s := New(idx, health, nil, testCfg(), Options{})
		defer s.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		result, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()})
		if err != nil {
			t.Fatal("search waited for slow indexer before starting health", err)
		}
		if result.Release.ID != "a" || idx.grabs.Load() != 1 || health.calls.Load() != 1 {
			t.Fatalf("preparation was repeated: result=%v grabs=%d health=%d", result, idx.grabs.Load(), health.calls.Load())
		}
		// The health result and final indexer response become runnable
		// together; either may win without repeating preparation.
		if got := s.Traces()[0].Discovery; len(got) != 1 || (got[0].Path != "live-complete" && got[0].Path != "live-early") || got[0].Count != 1 {
			t.Fatalf("discovery trace: %+v", got)
		}
		synctest.Wait()
		cached, ok := s.peekSearchCache(searchCacheKey(searchRequestFor(matrixTitle())))
		if !ok || len(cached) != 1 || cached[0].ID != "a" {
			t.Fatalf("completed search was not retained: %+v, cached=%v", cached, ok)
		}
	})
}

func TestAutoSlotOverlapsHealthAndKeepsLateHigherQuality(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := rel("first", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)
		late := rel("late", "The.Signal.1999.2160p.UHD.BluRay.HEVC-GROUP", 20000)
		idx := &stagedIndexer{first: []core.Release{first}, rest: []core.Release{late}, gap: 4 * time.Second}
		checked := make(chan struct{})
		health := &pipelineHealth{checked: checked}
		s := New(idx, health, nil, testCfg(), Options{})
		defer s.Close()

		start := time.Now()
		checkedEarly := make(chan time.Duration, 1)
		go func() {
			<-checked
			checkedEarly <- time.Since(start)
		}()
		result, err := s.Resolve(t.Context(), core.ResolveRequest{
			Title: matrixTitle(), Client: appleTVCaps(), Prefer: core.KindAutoVersionID,
		})
		if err != nil || result.Release.ID != "late" || result.VersionSelector != core.KindAutoVersionID {
			t.Fatalf("auto selection: %v %v", result, err)
		}
		if firstCheck := <-checkedEarly; firstCheck >= idx.gap || health.calls.Load() != 2 {
			t.Fatalf("first health check finished at %s, ran %d checks", firstCheck, health.calls.Load())
		}
	})
}

func TestEarlyHealthDoesNotPromoteLowerQuality(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lo := rel("lo", "The.Signal.1999.1080p.BluRay.x264-GROUP", 4000)
		hi := rel("hi", "The.Signal.1999.2160p.UHD.BluRay.HEVC-GROUP", 20000)
		checked := make(chan struct{})
		finalReady := make(chan struct{})
		idx := &pipelinedIndexer{
			first: []core.Release{lo}, final: []core.Release{lo, hi},
			checked: checked, finalReady: finalReady,
		}
		s := New(idx, &pipelineHealth{checked: checked, finalReady: finalReady}, nil, testCfg(), Options{})
		defer s.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		result, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()})
		if err != nil || result.Release.ID != "hi" {
			t.Fatalf("early check changed quality policy: %v %v", result, err)
		}
	})
}

func TestDeliveryEvidenceExpiresAndRespectsClientCap(t *testing.T) {
	now := time.Now()
	s := New(&fakeIndexer{}, nil, nil, testCfg(), Options{Now: func() time.Time { return now }})
	defer s.Close()
	r := core.Release{ID: "large", Size: 6_000_000_000}
	title := &core.Title{Runtime: 1000 * time.Second}
	for range 3 {
		s.ObserveSourceDelivery(r, 3_000_000)
		now = now.Add(3 * time.Second)
	}
	// Unverified delivery estimates are a soft tie-break only, never a hard gate.
	if bw, soft, reason := s.deliveryFitReason(r, core.ClientCaps{}, title); bw != 0 || soft != -1 || reason != "" {
		t.Fatalf("unverified delivery estimate produced bw=%d soft=%d reason=%q, want 0, -1, \"\"", bw, soft, reason)
	}
	// Unbiased EWMA recovers upward when faster burst samples arrive instead of
	// ratcheting monotonically downward.
	for range 8 {
		s.ObserveSourceDelivery(r, 12_000_000)
		now = now.Add(3 * time.Second)
	}
	if bw, soft, _ := s.deliveryFitReason(r, core.ClientCaps{}, title); bw != 0 || soft != 0 {
		t.Fatalf("EWMA remained pinned downward after fast samples: bw=%d soft=%d", bw, soft)
	}
	// Stall-backed evidence applies the hard -1 bandwidth gate and honest source wording.
	s.ObserveSourceStall(r, 3_000_000)
	if bw, _, reason := s.deliveryFitReason(r, core.ClientCaps{}, title); bw != -1 || reason != "needs 48.0 Mbps; recent reads from your Usenet provider ran at 24.0 Mbps" {
		t.Fatalf("stall evidence: bw=%d reason=%q", bw, reason)
	}
	r.Size = 1_000_000_000
	if s.deliveryFit(r, core.ClientCaps{MaxBitrateKbps: 12_000}, title) != 1 {
		t.Fatal("sustainable source did not fit client cap")
	}
	if bw, _, reason := s.deliveryFitReason(r, core.ClientCaps{MaxBitrateKbps: 1000}, title); bw != -1 || !strings.HasPrefix(reason, "larger than the client's connection carries:") {
		t.Fatalf("client cap bypassed or misworded: bw=%d reason=%q", bw, reason)
	}
	now = now.Add(3 * time.Minute)
	r.Size = 6_000_000_000
	if bw, soft, _ := s.deliveryFitReason(r, core.ClientCaps{}, title); bw != 0 || soft != 0 {
		t.Fatalf("stale stall/throughput restricted future playback: bw=%d soft=%d", bw, soft)
	}
}

func TestDeliveryEstimateDoesNotOverridePreferredReleaseWithoutStall(t *testing.T) {
	now := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	title := &core.Title{
		Key: core.MovieKey(1487), Type: core.TypeMovie,
		IDs:   core.IDs{TMDB: 1487, IMDB: "tt0167190"},
		Title: "Hellboy", Year: 2004, Runtime: 100 * time.Minute, // 6000 s
		Released: time.Date(2004, 4, 2, 0, 0, 0, 0, time.UTC),
	}
	// 5_175_000_000 * 8 / 6000 = 6.9 Mbps; 2_250_000_000 * 8 / 6000 = 3.0 Mbps.
	preferred := core.Release{
		ID: "preferred", GUID: "preferred", Indexer: "fake",
		Name:    "Hellboy.2004.DUAL.PORTUGUESE.1080p.WEB-DL.DDP5.1.H.264-GRP",
		NZBURL:  "nzb:preferred",
		Size:    5_175_000_000,
		PubDate: now.Add(-10 * 24 * time.Hour),
	}
	light := core.Release{
		ID: "light", GUID: "light", Indexer: "fake",
		Name:    "Hellboy.2004.1080p.WEB-DL.AAC2.0.H.264-SMALL",
		NZBURL:  "nzb:light",
		Size:    2_250_000_000,
		PubDate: now.Add(-10 * 24 * time.Hour),
	}

	cfg := testCfg()
	caps := webCaps()
	caps.AudioCodecs = append(caps.AudioCodecs, "eac3")
	cfg.Resolver.SearchCacheTTL = 0
	for i := range cfg.Quality.Profiles {
		if cfg.Quality.Profiles[i].Name == "1080p" {
			cfg.Quality.Profiles[i].PreferredLanguages = []string{"pt-BR", "en"}
			cfg.Quality.Profiles[i].CustomFormatScores = map[string]int{
				core.AudioFormat("eac3"): 4,
			}
		}
	}
	idx := &fakeIndexer{releases: []core.Release{light, preferred}}
	s := New(idx, fakeHealth{}, nil, cfg, Options{Now: func() time.Time { return now }})
	defer s.Close()

	// Feed unverified 5.1 Mbps (637_500 B/s) delivery samples with no stall.
	for range 4 {
		s.ObserveSourceDelivery(preferred, 637_500)
		now = now.Add(3 * time.Second)
	}
	res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: caps})
	if err != nil {
		t.Fatalf("resolve without stall: %v", err)
	}
	if res.Release.ID != "preferred" {
		t.Fatalf("unverified 5.1 Mbps estimate overrode preferred score-4 release: got %q", res.Release.ID)
	}
	tr := s.Traces()[0]
	for _, c := range tr.Candidates {
		if c.ReleaseID == "preferred" && strings.Contains(c.CompatibilityReason, "connection carries") {
			t.Fatalf("preferred release carried misleading client-connection wording: %q", c.CompatibilityReason)
		}
	}

	// Among otherwise equal candidates (same quality, language and score 4),
	// the soft delivery signal still breaks the tie in favour of the lighter encode.
	equalLight := core.Release{
		ID: "equal-light", GUID: "equal-light", Indexer: "fake",
		Name:    "Hellboy.2004.DUAL.PORTUGUESE.1080p.WEB-DL.DDP5.1.H.264-LIGHT",
		NZBURL:  "nzb:equal-light",
		Size:    2_625_000_000, // 3.5 Mbps <= 5.1 * 0.75 (3.825 Mbps)
		PubDate: now.Add(-10 * 24 * time.Hour),
	}
	sTie := New(&fakeIndexer{releases: []core.Release{preferred, equalLight}}, fakeHealth{}, nil, cfg, Options{Now: func() time.Time { return now }})
	defer sTie.Close()
	for range 4 {
		sTie.ObserveSourceDelivery(preferred, 637_500)
		now = now.Add(3 * time.Second)
	}
	tieRes, err := sTie.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: caps})
	if err != nil || tieRes.Release.ID != "equal-light" {
		t.Fatalf("soft delivery tie-break among equal candidates: got %v (err=%v), want equal-light", tieRes, err)
	}

	// Once a real stall is recorded at 5.0 Mbps (625_000 B/s), the 6.9 Mbps
	// release becomes a fallback behind the sustainable 3.0 Mbps release, with
	// honest Usenet-provider wording.
	sStall := New(&fakeIndexer{releases: []core.Release{preferred, light}}, fakeHealth{}, nil, cfg, Options{Now: func() time.Time { return now }})
	defer sStall.Close()
	sStall.ObserveSourceStall(preferred, 625_000)
	vela := caps
	vela.Protocol, vela.ClientID, vela.ClientIP = "vela", "device", "192.0.2.1"
	stallRes, err := sStall.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: vela})
	if err != nil {
		t.Fatalf("resolve after stall: %v", err)
	}
	if stallRes.Release.ID != "light" || stallRes.AutoSelectionReason != core.AutoSourceDelivery {
		t.Fatalf("stall at 5.0 Mbps did not demote 6.9 Mbps release: got %q", stallRes.Release.ID)
	}
	if len(stallRes.Alternates) == 0 || stallRes.Alternates[0].ID != "preferred" {
		t.Fatalf("heavier release was not retained as fallback alternate: %+v", stallRes.Alternates)
	}
	stallTrace := sStall.Traces()[0]
	foundReason := false
	for _, c := range stallTrace.Candidates {
		if c.ReleaseID == "preferred" {
			foundReason = true
			want := "needs 6.9 Mbps; recent reads from your Usenet provider ran at 5.0 Mbps"
			if !strings.Contains(c.CompatibilityReason, want) {
				t.Fatalf("compatibility reason = %q, want substring %q", c.CompatibilityReason, want)
			}
			if strings.Contains(c.CompatibilityReason, "connection carries") {
				t.Fatalf("source stall blamed client connection: %q", c.CompatibilityReason)
			}
		}
	}
	if !foundReason {
		t.Fatal("preferred candidate missing from trace")
	}

	// tvOS can report 1.2 Mbps of cache fill on a much faster link.
	// Auto needs both repeated samples and a stall on the same device.
	now = now.Add(3 * time.Minute)
	vela.Platform, vela.MaxHeight = "tvOS", 1080
	req := core.ResolveRequest{Title: title, Client: vela, User: &core.User{ID: 1}}
	resolve := func(wantID string, wantReason core.AutoSelectionReason) {
		t.Helper()
		got, err := sStall.Resolve(t.Context(), req)
		if err != nil || got.Release.ID != wantID || got.AutoSelectionReason != wantReason {
			t.Fatalf("Auto = %v (%v), want %s with reason %q", got, err, wantID, wantReason)
		}
	}
	for range 3 {
		sStall.ObserveClientThroughput(req.User.ID, vela, 1_200_000)
		now = now.Add(clientSampleInterval)
	}
	resolve("preferred", "")
	sStall.ObserveClientStall(req.User.ID, vela)
	if got := sStall.ClientDeliveryBudgetKbps(req.User.ID, vela); got != 3500 {
		t.Fatalf("1080p device budget = %d kbps, want 3500", got)
	}
	resolve("light", core.AutoConnectionEstimate)
	req.Client.MaxHeight = 2160
	if got := sStall.ClientDeliveryBudgetKbps(req.User.ID, req.Client); got != 8000 {
		t.Fatalf("4K device budget = %d kbps, want 8000", got)
	}
	resolve("preferred", "")
	req.Client = vela
	req.Client.ClientID = "another-device"
	for range 3 {
		sStall.ObserveClientThroughput(req.User.ID, req.Client, 1_200_000)
		now = now.Add(clientSampleInterval)
	}
	resolve("preferred", "")
	req.Client = vela
	req.Client.Protocol = "plex"
	resolve("preferred", "")
	req.Client = vela
	now = now.Add(clientSampleLifetime)
	for range 3 {
		sStall.ObserveClientThroughput(req.User.ID, vela, 1_200_000)
		now = now.Add(clientSampleInterval)
	}
	resolve("preferred", "")
}

// These delays represent two independent waits, not a production benchmark.
// The before adapter hides StreamingIndexer, matching the old serial path.
type timedPipelineIndexer struct {
	fakeIndexer
	releases []core.Release
}

func (p *timedPipelineIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return p.SearchWith(ctx, req, nil)
}
func (p *timedPipelineIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	if arrived != nil {
		arrived(p.releases)
	}
	select {
	case <-time.After(150 * time.Millisecond):
		return p.releases, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (p *timedPipelineIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	return []byte(r.ID), nil
}

type serialPipelineIndexer struct{ core.Indexer }
type timedPipelineHealth struct{}

func (timedPipelineHealth) Check(ctx context.Context, _ []byte) (bool, error) {
	select {
	case <-time.After(150 * time.Millisecond):
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}
func TestMeasuredSearchPipeline(t *testing.T) {
	var times [2]time.Duration
	for i := range 2 {
		idx := &timedPipelineIndexer{releases: []core.Release{rel("a", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)}}
		var source core.Indexer = idx
		if i == 0 {
			source = serialPipelineIndexer{idx}
		}
		s := New(source, timedPipelineHealth{}, nil, testCfg(), Options{})
		start := time.Now()
		result, err := s.Resolve(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()})
		times[i] = time.Since(start)
		s.Close()
		if err != nil || result.Release.ID != "a" {
			t.Fatalf("selection changed: %v %v", result, err)
		}
	}
	t.Logf("controlled 150ms discovery + 150ms validation: serial=%s pipelined=%s", times[0], times[1])
}

func TestReleasePolicyStartsOnPrimaryWithoutWaitingForSlowIndexer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := rel("primary", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-PRIMARY", 8000)
		r.Info = core.ReleaseInfo{Title: "The Signal", Year: 1999, Height: 1080, Source: core.SourceWEBDL, VideoCodec: "h264", Group: "PRIMARY", Languages: []string{"english"}}
		idx := &slowTailIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{r}}}
		s := serviceWithRules(t, idx, fakeHealth{}, groupPolicy())
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		got, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		if err != nil || got.Release.ID != "primary" {
			t.Fatalf("release-policy search waited for a hung indexer: %+v %v", got, err)
		}
		if idx.joined.Load() {
			t.Fatal("early start cancelled the remaining indexer search")
		}
	})
}

func TestBackgroundSearchCachesCompleteFleet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := rel("fast", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)
		late := rel("late", "The.Signal.1999.2160p.UHD.BluRay.HEVC-GROUP", 20000)
		idx := &stagedIndexer{first: []core.Release{first}, rest: []core.Release{late}, gap: 2 * time.Second}
		s := New(idx, fakeHealth{}, nil, testCfg(), Options{})
		t.Cleanup(func() { s.Close() })
		got, err := s.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		if err != nil || got.Release.ID != "fast" {
			t.Fatalf("early start: %+v %v", got, err)
		}
		if entry, ok := s.searchEntryFor(searchRequestFor(matrixTitle())); !ok || !entry.incomplete || len(entry.results) != 1 {
			t.Fatalf("early cache: hit=%t incomplete=%t candidates=%d", ok, entry.incomplete, len(entry.results))
		}
		time.Sleep(2 * time.Second)
		entry, ok := s.searchEntryFor(searchRequestFor(matrixTitle()))
		if !ok || entry.incomplete || len(entry.results) != 2 {
			t.Fatalf("final cache: hit=%t incomplete=%t candidates=%d", ok, entry.incomplete, len(entry.results))
		}
	})
}

// One fast indexer answers with many releases at once while another never
// finishes. The top-ranked candidates all fail their check; Play must keep
// checking further down the arrived list instead of waiting out the slow
// indexer (lab: 60 s to start a never-played episode).
func TestFailedEarlyChecksKeepCheckingArrivedCandidates(t *testing.T) {
	var releases []core.Release
	unhealthy := map[string]bool{}
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("bad%02d", i)
		releases = append(releases, rel(id, fmt.Sprintf("The.Signal.1999.1080p.BluRay.x264-G%02d", i), 6000+int64(i)))
		unhealthy["nzb:"+id] = true
	}
	releases = append(releases, rel("good", "The.Signal.1999.720p.WEB-DL.x264-GOOD", 2000))
	idx := &slowTailIndexer{fakeIndexer: fakeIndexer{releases: releases}}
	cfg := testCfg()
	cfg.Resolver.MaxCandidates = 40
	s := New(idx, fakeHealth{unhealthy: unhealthy}, nil, cfg, Options{})
	t.Cleanup(func() { s.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if err != nil || result.Release.ID != "good" {
		t.Fatalf("want the first healthy arrived candidate without waiting for the slow indexer: %v %v", result, err)
	}
}

// Two torrents can share a name and size but be different swarms; only one
// may be cached. Lab: Running Man E09 had three such copies and Play waited
// out a 30 s indexer because the cached one was never checked early.
func TestSameNameTorrentsWithDifferentHashesAreCheckedSeparately(t *testing.T) {
	name := "The.Signal.1999.1080p.BluRay.x264-GROUP"
	bad := rel("bad", name, 6000)
	bad.Protocol, bad.InfoHash = "torrent", "aaaa"
	good := rel("good", name, 6000)
	good.Protocol, good.InfoHash = "torrent", "bbbb"
	idx := &slowTailIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{bad, good}}}
	s := New(idx, fakeHealth{unhealthy: map[string]bool{"nzb:bad": true}}, nil, testCfg(), Options{})
	t.Cleanup(func() { s.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if err != nil || result.Release.ID != "good" {
		t.Fatalf("want the cached copy without waiting for the slow indexer: %v %v", result, err)
	}
}

// grabCountingIndexer streams its whole answer at once and counts NZB grabs.
type grabCountingIndexer struct {
	fakeIndexer
	grabs atomic.Int32
}

func (g *grabCountingIndexer) SearchWith(ctx context.Context, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	res, err := g.Search(ctx, req)
	arrived(res)
	return res, err
}

func (g *grabCountingIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	g.grabs.Add(1)
	return []byte("nzb:" + r.ID), nil
}

type slowHealth struct{ cost time.Duration }

func (h slowHealth) Check(ctx context.Context, _ []byte) (bool, error) {
	select {
	case <-time.After(h.cost):
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// Every Usenet health check downloads an NZB, one of the indexer's daily
// grabs. With several equivalent releases on offer, a healthy title that
// checks within the hedge delay costs exactly one grab, through early
// checks and ranked validation alike; a slow check gets one hedge.
func TestHealthyTitleCostsOneGrab(t *testing.T) {
	for _, tc := range []struct {
		cost  time.Duration
		grabs int32
	}{
		{time.Second, 1},
		// Slower than the hedge delay but inside the lead's grace: exactly
		// at rankedSourceGrace the check finishing and the stall timer tie
		// at one fake instant, and a stalled lead may add a third check.
		{rankedSourceGrace - 100*time.Millisecond, 2},
	} {
		synctest.Test(t, func(t *testing.T) {
			var releases []core.Release
			for i := range 6 {
				releases = append(releases, rel(fmt.Sprint("r", i), fmt.Sprintf("The.Signal.1999.1080p.BluRay.x264-GRP%d", i), 8000-int64(i)))
			}
			idx := &grabCountingIndexer{fakeIndexer: fakeIndexer{releases: releases}}
			s := New(idx, slowHealth{cost: tc.cost}, nil, testCfg(), Options{})
			defer s.Close()
			start := time.Now()
			res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
			if err != nil || res == nil {
				t.Fatal(err)
			}
			if got := idx.grabs.Load(); got != tc.grabs {
				t.Fatalf("check taking %s: %d grabs, want %d", tc.cost, got, tc.grabs)
			}
			if elapsed := time.Since(start); elapsed > tc.cost+discoveryWindow {
				t.Fatalf("check taking %s resolved in %s", tc.cost, elapsed)
			}
		})
	}
}

type accountThroughputIndexer struct {
	fakeIndexer
	rate float64
}

func (i *accountThroughputIndexer) RecentSourceThroughput(core.Release) float64 {
	return i.rate
}

func TestDebridAccountEstimateIsSoftAndPreservesStallEvidence(t *testing.T) {
	idx := &accountThroughputIndexer{rate: 875_000} // 7 Mbps
	s := New(idx, nil, nil, testCfg(), Options{})
	defer s.Close()
	r := core.Release{ID: "preferred", Protocol: core.ProtocolTorrent, Size: 2_250_000_000}
	title := &core.Title{Runtime: 1000 * time.Second} // 18 Mbps
	bw, soft, reason := s.deliveryFitReason(r, core.ClientCaps{}, title)
	if bw != 0 || soft != -1 || reason != "" {
		t.Fatalf("account estimate: bandwidth=%d delivery=%d reason=%q", bw, soft, reason)
	}

	idx.rate = 27_500_000 // 220 Mbps on the account, but this release stalled
	s.ObserveSourceStall(r, 875_000)
	bw, soft, reason = s.deliveryFitReason(r, core.ClientCaps{}, title)
	if bw != -1 || soft != -1 || !strings.Contains(reason, "recent reads from this source") {
		t.Fatalf("stall evidence: bandwidth=%d delivery=%d reason=%q", bw, soft, reason)
	}
}

type fallbackTailIndexer struct {
	fakeIndexer
	later core.Release
	grabs atomic.Int64
}

func (f *fallbackTailIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	f.searches.Add(1)
	arrived(f.releases)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(playStartDeadline + 250*time.Millisecond):
		// This tier is still in flight when foreground validation starts.
	}
	arrived([]core.Release{f.later})
	return append(append([]core.Release(nil), f.releases...), f.later), nil
}

func (f *fallbackTailIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	f.grabs.Add(1)
	return f.fakeIndexer.FetchNZB(ctx, r)
}

func TestAutoContinuesAfterFourEarlyCandidatesAreRuledOut(t *testing.T) {
	for _, tc := range []struct {
		name, selector string
	}{
		{name: "implicit Auto"},
		{name: "Auto slot", selector: core.KindAutoVersionID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testCfg()
				for i := range cfg.Quality.Profiles {
					cfg.Quality.Profiles[i].Language = "English"
					cfg.Quality.Profiles[i].AudioLanguageMode = core.AudioLanguageModeRequired
				}
				idx := &fallbackTailIndexer{
					fakeIndexer: fakeIndexer{releases: []core.Release{
						rel("french", "The.Signal.1999.French.1080p.WEB-DL.x264-ONE", 6000),
						rel("german", "The.Signal.1999.German.1080p.WEB-DL.x264-TWO", 6000),
						rel("namesake", "Other.Signal.1999.English.1080p.WEB-DL.x264-THREE", 6000),
						rel("broken", "The.Signal.1999.English.1080p.WEB-DL.x264-FOUR", 6000),
					}},
					later: rel("healthy", "The.Signal.1999.English.1080p.WEB-DL.x264-FIVE", 6200),
				}
				var checks atomic.Int64
				s := New(idx, fakeHealth{unhealthy: map[string]bool{"broken": true}, checks: &checks}, nil, cfg, Options{})
				defer s.Close()
				ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), 10*time.Second)
				defer cancel()
				got, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), Prefer: tc.selector})
				if err != nil || got.Release.ID != idx.later.ID {
					t.Fatalf("Auto got %v, %v, want %s", got, err, idx.later.ID)
				}
				if searches, grabs, health := idx.searches.Load(), idx.grabs.Load(), checks.Load(); searches != 1 || grabs != 2 || health != 2 {
					t.Fatalf("searches, grabs, health checks = %d, %d, %d, want 1, 2, 2", searches, grabs, health)
				}
				trace := s.Traces()[0]
				if len(trace.Discovery) == 0 || trace.Discovery[0].Path != "live-early" || trace.Discovery[0].Count != 4 {
					t.Fatalf("expected four early results: %+v", trace.Discovery)
				}
			})
		})
	}
}

type foregroundAdmissionIndexer struct {
	fakeIndexer
	tailAnswered   bool
	foldersChecked bool
}

func (i *foregroundAdmissionIndexer) LocalFileReleases(context.Context, core.SearchRequest) ([]core.Release, bool) {
	i.foldersChecked = true
	return nil, true
}

func (i *foregroundAdmissionIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	arrived(i.releases)
	select {
	case <-time.After(rankedSourceGrace):
		i.tailAnswered = true
		return i.releases, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestForegroundAudioAdmissionKeepsDiscoveryRunning(t *testing.T) {
	for _, protocol := range []core.Protocol{"jellyfin", "plex", "vela"} {
		t.Run(string(protocol), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := rel("fast", "The.Signal.1999.1080p.BluRay.ENG.x264-GROUP", 6000)
				idx := &foregroundAdmissionIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{r}}}
				cfg := testCfg()
				svc := New(idx, fakeHealth{}, nil, cfg, Options{})
				defer svc.Close()
				ctx, _ := core.WithAudioSearch(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), nil)
				caps := webCaps()
				caps.Protocol = protocol
				got, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: caps, User: &core.User{AudioLanguages: []string{"en"}}})
				if err != nil || got.Release.ID != r.ID {
					t.Fatalf("cold resolve = %+v, %v", got, err)
				}
				synctest.Wait()
				if !idx.foldersChecked || idx.tailAnswered {
					t.Fatalf("folder check=%t, unrelated source answered=%t", idx.foldersChecked, idx.tailAnswered)
				}
			})
		})
	}
}
