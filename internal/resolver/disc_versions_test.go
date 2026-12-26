package resolver

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

func TestVelaVersionSlotsIncludeHealthyUsenetVaultSourcesWithoutSearch(t *testing.T) {
	title := &core.Title{Key: core.MovieKey(9799), Type: core.TypeMovie, Title: "The Fast and the Furious", Year: 2001}
	const discID = "stored-disc-id"
	library := &replayVault{entries: []vault.Entry{
		{Key: "healthy", CacheID: discID, Kind: vault.KindUsenet, Health: vault.HealthOK, HealthAt: time.Now(),
			Name: "The.Fast.and.the.Furious.2001.Multi.Complete.UHD.BluRay-MAMA", Size: 58 << 30},
		{Key: "unknown", CacheID: "unknown-disc-id", Kind: vault.KindUsenet,
			Name: "The.Fast.and.the.Furious.2001.Multi.Complete.UHD.BluRay-UNKNOWN", Size: 57 << 30},
	}}
	idx := &fakeIndexer{}
	cfg := testCfg()
	cfg.Quality.Default = "4K"
	svc := New(idx, fakeHealth{}, nil, cfg, Options{Vault: library})
	defer svc.Close()
	req := core.ResolveRequest{Title: title, Client: webCaps()}
	req.Client.Protocol = "vela"
	req.Client.MaxHeight = 2160
	for _, ctx := range []context.Context{t.Context(), core.WithLocalResponse(t.Context())} {
		versions, err := svc.VersionSlots(ctx, req, core.MaxVariants, true)
		if err != nil {
			t.Fatal(err)
		}
		disc := firstDiscVariant(versions)
		if disc == nil || disc.Release.ID != discID || disc.Availability == core.VersionUnavailable {
			t.Fatalf("expected healthy Usenet disc in %d versions, got %v", len(versions), disc)
		}
		if slices.ContainsFunc(versions, func(v core.ReleaseVariant) bool { return v.Release.ID == "unknown-disc-id" }) {
			t.Fatalf("vault-only release with unknown health was offered: %+v", versions)
		}
	}
	if n := idx.searches.Load(); n != 0 {
		t.Fatalf("version slots made %d indexer searches", n)
	}
}

func TestDiscReleaseOfferMarkers(t *testing.T) {
	for name, want := range map[string]string{
		"Shrek.2.2004.WIDESCREEN.NTSC.USA.DVD9-AndreMor":                              "dvd",
		"Spirited.Away.2001.FULLSCREEN.DISC2.RERELEASE.REPACK.NTSC.USA.DVD5-AndreMor": "dvd",
		"Hans.Zimmer.Live.in.Prague.2017.2160p.COMPLETE.UHD.BLURAY-SNTN":              "bluray",
		"Zootopia.2.2025.COMPLETE.UHD.BLURAY-TMT":                                     "bluray",
		"Movie.2001.2160p.UHD.BLURAY.REMUX":                                           "",
		"Movie.1999.PAL.DVD9.REMUX-GRP":                                               "",
		"Movie.2001.COMPLETE.UHD.BLURAY.REMUX-GRP":                                    "",
		"Movie.2001.DVD9.DVDRip.x264-GRP":                                             "",
		"Movie.2001.DVDRip":                                                           "",
	} {
		if got := releaseparse.DiscBackupFormat(name); got != want {
			t.Errorf("%s => %q, want %q", name, got, want)
		}
	}
}

func TestResolveSetAsideSlowRecordsReasonWithoutFailover(t *testing.T) {
	first := rel("slow-first", "The.Signal.1999.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-GRP", 24000)
	second := rel("healthy-second", "The.Signal.1999.1080p.WEB-DL.H264.EAC3-GRP", 8000)
	svc := New(&fakeIndexer{releases: []core.Release{first, second}}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()

	res, err := svc.Resolve(t.Context(), core.ResolveRequest{
		Title:        matrixTitle(),
		Client:       appleTVCaps(),
		SetAsideSlow: []string{first.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Release.ID != second.ID {
		t.Fatalf("resolved %s, want %s", res.Release.ID, second.ID)
	}
	if slices.ContainsFunc(res.Alternates, func(r core.Release) bool { return r.ID == first.ID }) {
		t.Fatalf("set-aside release %s remained in alternates: %+v", first.ID, res.Alternates)
	}
	traces := svc.Traces()
	if len(traces) == 0 {
		t.Fatal("missing resolution trace")
	}
	tr := traces[0]
	if tr.Failover {
		t.Fatalf("set-aside slow trace recorded Failover=true: %+v", tr)
	}
	var sawSetAside bool
	for _, c := range tr.Candidates {
		if c.ReleaseID != first.ID {
			continue
		}
		if !c.Rejected || c.Reason != ReasonSetAsideSlow {
			t.Fatalf("candidate %s rejected=%v reason=%q, want %q", first.ID, c.Rejected, c.Reason, ReasonSetAsideSlow)
		}
		if bucket := rejectionBucket(c); bucket != "delivery" {
			t.Fatalf("rejectionBucket(%q) = %q, want delivery", c.Reason, bucket)
		}
		sawSetAside = true
	}
	if !sawSetAside {
		t.Fatalf("trace omitted set-aside candidate %s: %+v", first.ID, tr.Candidates)
	}
}

func TestDiscVariantsReturnsBeforeSlowIndexer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disc := withParsed(core.Release{
			ID: "disc", Indexer: "gated-stream", Name: "The.Signal.1999.1080p.COMPLETE.BLURAY-FAST",
			Size: 25 << 30, PubDate: time.Now().Add(-time.Hour), NZBURL: "https://example.invalid/disc",
		})
		idx := &gatedStreamIndexer{batch1: []core.Release{disc}, batch1Sent: make(chan struct{}), releaseSlow: make(chan struct{})}
		svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
		defer svc.Close()
		defer close(idx.releaseSlow)
		title := matrixTitle()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		req := core.ResolveRequest{Title: title, Client: appleTVCaps()}
		started := time.Now()
		got, err := svc.DiscVariants(core.WithExplicitPlay(core.WithDiscNavigation(ctx)), req, disc.ID, nil)
		if err != nil || !slices.ContainsFunc(got, func(v core.ReleaseVariant) bool {
			return v.DiscFormat == "bluray" && v.Release.ID == disc.ID
		}) {
			t.Fatalf("eligible disc did not return while slow indexer was blocked: %v, %v", got, err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("progressive disc discovery took %v", elapsed)
		}
		if entry, cached := svc.searchEntryFor(svc.searchRequest(ctx, title)); !cached || !entry.incomplete {
			t.Fatal("partial discovery was not cached as incomplete")
		}
		req.Prefer, req.PreferredOnly = disc.ID, true
		resolved, err := svc.Resolve(core.WithDiscNavigation(ctx), req)
		if err != nil || resolved == nil || resolved.Release.ID != disc.ID {
			t.Fatalf("selected disc could not resolve with indexer still blocked: %v, %v", resolved, err)
		}
	})
}

func TestDiscVariantsUsesNormalRankingNotDiscoveryOrder(t *testing.T) {
	dvd := withParsed(core.Release{
		ID: "dvd", Indexer: "gated-stream", Name: "The.Signal.1999.WIDESCREEN.NTSC.USA.DVD9-FIRST",
		Size: 7 << 30, PubDate: time.Now().Add(-time.Hour), NZBURL: "https://example.invalid/dvd",
	})
	bluray := withParsed(core.Release{
		ID: "bluray", Indexer: "gated-stream", Name: "The.Signal.1999.1080p.COMPLETE.BLURAY-SECOND",
		Size: 25 << 30, PubDate: time.Now().Add(-time.Hour), NZBURL: "https://example.invalid/bluray",
	})
	for _, tc := range []struct {
		name string
		in   []core.Release
		want string
	}{
		{name: "dvd arrives first", in: []core.Release{dvd, bluray}, want: bluray.ID},
		{name: "bluray arrives first", in: []core.Release{bluray, dvd}, want: bluray.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := &gatedStreamIndexer{batch1: tc.in, batch1Sent: make(chan struct{}), releaseSlow: make(chan struct{})}
			svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			defer svc.Close()
			defer close(idx.releaseSlow)
			started := time.Now()
			got, err := svc.DiscVariants(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}, "", nil)
			elapsed := time.Since(started)
			first := firstDiscVariant(got)
			if err != nil || first == nil || first.Release.ID != tc.want {
				t.Fatalf("DiscVariants first = %+v, err=%v; want %s", got, err, tc.want)
			}
			if elapsed > 2*time.Second {
				t.Fatalf("progressive disc offer took %v", elapsed)
			}
			t.Logf("progressive first eligible offer in %v", elapsed)
		})
	}
}

func TestDiscVariantsRanksViewerLanguage(t *testing.T) {
	german := withParsed(core.Release{ID: "german", Indexer: "gated-stream", Name: "The.Signal.1999.GERMAN.1080p.COMPLETE.BLURAY-GER", Size: 25 << 30})
	english := withParsed(core.Release{ID: "english", Indexer: "gated-stream", Name: "The.Signal.1999.ENGLISH.1080p.COMPLETE.BLURAY-ENG", Size: 25 << 30})
	idx := &gatedStreamIndexer{batch1: []core.Release{german, english}, batch1Sent: make(chan struct{}), releaseSlow: make(chan struct{})}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	defer close(idx.releaseSlow)
	got, err := svc.DiscVariants(t.Context(), core.ResolveRequest{
		Title: matrixTitle(), User: &core.Viewer{ID: 7, AudioLanguages: []string{"en"}}, Client: appleTVCaps(),
	}, "", nil)
	if first := firstDiscVariant(got); err != nil || first == nil || first.Release.ID != english.ID {
		t.Fatalf("English viewer disc order = %+v, err=%v; want English first", got, err)
	}
}

func TestDiscVariantsRanks3DBelow2D(t *testing.T) {
	threeD := withParsed(core.Release{ID: "3d", Indexer: "gated-stream", Name: "The.Signal.1999.1080p.COMPLETE.BLURAY.3D-THREED", Size: 25 << 30})
	twoD := withParsed(core.Release{ID: "2d", Indexer: "gated-stream", Name: "The.Signal.1999.1080p.COMPLETE.BLURAY-TWOD", Size: 25 << 30})
	idx := &gatedStreamIndexer{batch1: []core.Release{threeD, twoD}, batch1Sent: make(chan struct{}), releaseSlow: make(chan struct{})}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	defer close(idx.releaseSlow)
	got, err := svc.DiscVariants(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}, "", nil)
	if first := firstDiscVariant(got); err != nil || first == nil || first.Release.ID != twoD.ID {
		t.Fatalf("2D/3D disc order = %+v, err=%v; want 2D first", got, err)
	}
}

func firstDiscVariant(vs []core.ReleaseVariant) *core.ReleaseVariant {
	for i := range vs {
		if vs[i].DiscFormat != "" {
			return &vs[i]
		}
	}
	return nil
}

func TestLocalVersionSlotsMergeDiscOfferFromLiveDiscovery(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	title := matrixTitle()
	title.Title, title.Year = "Shrek 2", 2004
	req := core.ResolveRequest{Title: title, Client: appleTVCaps()}
	req.Client.Protocol = "vela"
	search := searchRequestFor(title)
	normal := withParsed(core.Release{
		ID: "normal", Name: "Shrek.2.2004.720p.BluRay.x264-NORMAL", Size: 4 << 30,
	})
	svc.storeSearchCache(search, []core.Release{normal})
	warm, err := svc.VersionSlots(t.Context(), req, core.MaxVariants, true)
	if err != nil || len(warm) == 0 || warm[0].Release.ID == warm[0].ID {
		t.Fatalf("prime concrete detail snapshot: %+v, %v", warm, err)
	}
	disc := withParsed(core.Release{
		ID: "disc", Name: "Shrek.2.2004.WIDESCREEN.NTSC.USA.DVD9-AndreMor", Size: 7 << 30,
	})
	live := svc.beginLiveSearch(search)
	live.add(svc, []core.Release{disc})
	if current := svc.currentDiscVariants(t.Context(), req, core.MaxVariants); !slices.ContainsFunc(current, func(v core.ReleaseVariant) bool {
		return v.Release.ID == disc.ID && v.DiscFormat == "dvd"
	}) {
		t.Fatalf("live disc offer was not eligible: %+v (live=%+v)", current, svc.peekLiveSearch(searchCacheKey(search)))
	}
	got, err := svc.VersionSlots(core.WithLocalResponse(t.Context()), req, core.MaxVariants, true)
	if err != nil || !slices.ContainsFunc(got, func(v core.ReleaseVariant) bool {
		return v.Release.ID == disc.ID && v.DiscFormat == "dvd"
	}) {
		t.Fatalf("local detail hid live disc offer: %+v, %v", got, err)
	}
	svc.finishLiveSearch(live, nil)
	svc.storeSearchCache(search, []core.Release{normal})
	got, err = svc.VersionSlots(core.WithLocalResponse(t.Context()), req, core.MaxVariants, true)
	if err != nil || !slices.ContainsFunc(got, func(v core.ReleaseVariant) bool {
		return v.Release.ID == disc.ID && v.DiscFormat == "dvd"
	}) {
		t.Fatalf("local detail lost its disc after search refresh: %+v, %v", got, err)
	}
	got, err = svc.DiscVariants(core.WithDiscNavigation(t.Context()), req, disc.ID, nil)
	if first := firstDiscVariant(got); err != nil || first == nil || first.Release.ID != disc.ID {
		t.Fatalf("exact disc open lost its descriptor: %+v, %v", got, err)
	}
}

func TestCompleteBluRayIsAMovieRelease(t *testing.T) {
	const name = "Hans.Zimmer.Live.in.Prague.2017.2160p.COMPLETE.UHD.BLURAY-SNTN"
	info := releaseparse.Parse(name)
	if info.FullSeason {
		t.Fatal("complete disc marked as a season pack")
	}
	info.FullSeason = true // metadata cached by the older parser
	rel := core.Release{Name: name, Info: info}
	title := &core.Title{Type: core.TypeMovie, Title: "Hans Zimmer Live in Prague", Year: 2017}
	req := core.SearchRequest{Title: title.Title, Year: title.Year}
	if reason := rejectIdentity(rel, title, req, "en"); reason != "" {
		t.Fatalf("cached complete disc rejected: %s", reason)
	}
	rel.Info.Seasons = []int{1}
	if reason := rejectIdentity(rel, title, req, "en"); reason != "episode release for a movie request" {
		t.Fatalf("season disc unexpectedly accepted: %s", reason)
	}
}

func TestLocalVersionSlotsKeepAutoWhenDiscDiscoveredBeforeSnapshot(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	t.Cleanup(func() { _ = svc.Close() })
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
	req.Client.Protocol = "vela"
	ctx := core.WithLocalResponse(t.Context())
	// Hold the detail workers at their limit so this models the exact interval
	// between discovery publishing the disc and the detail snapshot arriving.
	svc.detailVariantWorkers = 2
	before, err := svc.VersionSlots(ctx, req, core.MaxVariants, true)
	if err != nil || len(before) == 0 || !before[0].Auto {
		t.Fatalf("cold Auto offer = %+v, %v", before, err)
	}
	disc := withParsed(core.Release{ID: "disc", Name: "The.Signal.1999.1080p.COMPLETE.BLURAY-GRP", Size: 25 << 30})
	live := svc.beginLiveSearch(searchRequestFor(req.Title))
	live.add(svc, []core.Release{disc})
	t.Cleanup(func() { svc.finishLiveSearch(live, nil) })
	after, err := svc.VersionSlots(ctx, req, core.MaxVariants, true)
	if err != nil || len(after) == 0 || after[0].ID != before[0].ID || !after[0].Auto {
		t.Fatalf("Auto selector %s missing after disc discovery: %+v, %v", before[0].ID, after, err)
	}
	if got := firstDiscVariant(after); got == nil || got.ID != disc.ID {
		t.Fatalf("disc offer missing after discovery: %+v", after)
	}
}

func TestDiscVariantsReusesCompletedSearchWithoutDisc(t *testing.T) {
	for _, tc := range []struct {
		name     string
		releases []core.Release
	}{
		{name: "ordinary movie", releases: []core.Release{rel("hd", "The.Signal.1999.1080p.WEB-DL.H264.AAC-GRP", 4000)}},
		{name: "no results"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := &fakeIndexer{releases: tc.releases}
			svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			t.Cleanup(func() { _ = svc.Close() })
			req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
			for range 2 {
				got, err := svc.DiscVariants(t.Context(), req, "", nil)
				if err != nil || firstDiscVariant(got) != nil {
					t.Fatalf("disc discovery = %+v, %v", got, err)
				}
			}
			if n := idx.searches.Load(); n != 1 {
				t.Fatalf("indexer searches = %d, want 1", n)
			}
		})
	}
}

func TestRankPassRejectsMissingTitle(t *testing.T) {
	var s Service
	_, _, _, err := s.rankPass(t.Context(), rankEnv{}, core.ResolveRequest{}, core.SearchRequest{}, core.QualityProfile{}, nil, nil, "")
	if !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("rankPass error = %v, want not found", err)
	}
}
