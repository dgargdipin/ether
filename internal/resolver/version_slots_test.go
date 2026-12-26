package resolver

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPickedOpenAlternativeUsesAnotherCopyAtAutoResolution(t *testing.T) {
	releases := []core.Release{
		rel("extended-remux", "The.Signal.1999.Extended.BluRay.2160p.Remux.DV.HDR10+.HEVC.DTS-HD.MA.7.1-ALPHA", 49900),
		rel("extended-web", "The.Signal.1999.Extended.Cut.2160p.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-BETA", 28700),
		rel("extended-hdr", "The.Signal.1999.Extended.2160p.UHD.BluRay.DTS-HD.HR.7.1.HDR.x265-GAMMA", 27400),
		rel("theatrical-dv", "The.Signal.1999.2160p.WEB-DL.DDP5.1.DV.HDR.H.265-DELTA", 16200),
		rel("theatrical-sdr", "The.Signal.1999.2160p.WEB-DL.DDP.5.1.H.265-EPSILON", 15900),
		rel("extended-encode", "The.Signal.1999.Extended.2160p.UHD.BDRip.HEVC.10bit.HDR.DTS-HR.7.1-ZETA", 28900),
		rel("extended-hd", "The.Signal.1999.Extended.1080p.BluRay.x265-ETA", 7500),
	}
	for _, unhealthy := range []string{"", "extended-web", "theatrical-sdr", "extended-hdr"} {
		t.Run("unhealthy="+unhealthy, func(t *testing.T) {
			cfg := testCfg()
			cfg.Resolver.SameQualityAlternatives = 1
			health := fakeHealth{}
			if unhealthy != "" {
				health.unhealthy = map[string]bool{unhealthy: true}
			}
			svc := New(&fakeIndexer{releases: releases}, health, nil, cfg, Options{})
			defer svc.Close()
			req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
			auto, err := svc.Resolve(t.Context(), req)
			if err != nil || auto == nil || auto.Release.Info.ResolutionTier() != 2160 {
				t.Fatalf("Auto = %+v, %v; want a playable 2160p copy", auto, err)
			}
			req.Prefer, req.PreferredOnly = (versionSlot{Kind: "alternative"}).id(), true
			for attempt := 1; attempt <= 2; attempt++ {
				picked, err := svc.Resolve(t.Context(), req)
				if err != nil || picked == nil || !picked.MatchesVersion(req.Prefer) || picked.Release.Info.ResolutionTier() != 2160 ||
					sameReleaseFile(picked.Release, auto.Release) || picked.Release.ID == unhealthy {
					t.Fatalf("attempt %d: picked %+v, %v; want a different healthy 2160p copy than Auto (%s)", attempt, picked, err, auto.Release.ID)
				}
			}
		})
	}
}

func TestPickedOpenAlternativeDoesNotStepDownAndRecordsUnavailableReason(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.SameQualityAlternatives = 1
	releases := []core.Release{
		rel("uhd", "The.Signal.1999.2160p.BluRay.Remux.DV.HEVC-ALPHA", 42000),
		rel("hd", "The.Signal.1999.1080p.BluRay.x264-BETA", 8500),
	}
	svc := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, cfg, Options{})
	defer svc.Close()
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
	auto, err := svc.Resolve(t.Context(), req)
	if err != nil || auto == nil || auto.Release.ID != "uhd" {
		t.Fatalf("Auto = %+v, %v; want uhd", auto, err)
	}
	req.Prefer, req.PreferredOnly = (versionSlot{Kind: "alternative"}).id(), true
	picked, err := svc.Resolve(t.Context(), req)
	if picked != nil || !errors.Is(err, core.ErrNotAvailable) || !strings.Contains(err.Error(), "picked version unavailable") {
		t.Fatalf("picked = %+v, %v; want a picked-version availability error", picked, err)
	}
	rows, _, historyErr := svc.History(t.Context(), HistoryFilter{Limit: 10})
	if historyErr != nil || !slices.ContainsFunc(rows, func(row HistoryRecord) bool { return row.Error == err.Error() }) {
		t.Fatalf("History = %+v, %v; want the picked-version reason", rows, historyErr)
	}
}

// Verify configured slots before discovery, the filled menu after discovery,
// and admission of an explicit choice including its unavailable-source fallback.
func TestConfiguredVersionSlots(t *testing.T) {
	for _, mode := range []string{"default", "higher", "resolution", "source", "both"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testCfg()
			cfg.Resolver.SameQualityAlternatives = 2
			cfg.Resolver.AlternativesPerResolution = mode == "resolution" || mode == "both"
			cfg.Resolver.AlternativesPerSource = mode == "source" || mode == "both"
			cfg.Resolver.OfferHigherVersions = mode != "default"
			idx := &fakeIndexer{releases: variantReleases()}
			svc := New(idx, fakeHealth{}, nil, cfg, Options{})
			defer svc.Close()
			req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
			ctx := context.Background()
			cold, err := svc.VersionSlots(ctx, req, core.MaxVariants, false)
			if err != nil || len(cold) < 2 || len(cold) > core.MaxVariants {
				t.Fatalf("cold slots %d: %v", len(cold), err)
			}
			ids := func(vs []core.ReleaseVariant) []string {
				out := []string{}
				for _, v := range vs {
					out = append(out, v.ID)
				}
				return out
			}
			want := 3
			if mode == "higher" {
				// Auto plus the configured alternatives and three offered tiers.
				want = 6
			} else if mode != "default" {
				want = core.MaxVariants
			}
			if len(cold) != want {
				t.Fatalf("configured slot count %d, want %d", len(cold), want)
			}
			before := ids(cold)
			if idx.searches.Load() != 0 {
				t.Fatal("browse searched")
			}
			primeSearchCache(t, svc, req.Client)
			searches := idx.searches.Load()
			warm, err := svc.VersionSlots(ctx, req, core.MaxVariants, true)
			if err != nil || len(warm) == 0 || warm[0].ID != before[0] {
				t.Fatalf("completed menu lost Auto: %v", err)
			}
			for _, v := range warm[1:] {
				if v.Release.ID == "" || strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix) {
					t.Fatalf("unexpected slot in completed menu: %+v", v)
				}
			}
			if idx.searches.Load() != searches {
				t.Fatal("labels searched")
			}
			found := false
			for _, v := range warm {
				if strings.Contains(v.Label, "GRP") {
					t.Fatalf("label exposed a release group: %q", v.Label)
				}
				found = found || (v.Auto && strings.HasPrefix(v.Label, "Auto · "))

			}
			if !found {
				t.Fatal("known releases lost their labels")
			}
			// Local responses keep the configured identities immediately and
			// acquire labels only through the bounded background snapshot.
			local := core.WithLocalResponse(ctx)
			immediate, e := svc.VersionSlots(local, req, core.MaxVariants, true)
			if e != nil || !reflect.DeepEqual(ids(immediate), ids(warm)) {
				t.Fatalf("local slots: %v", e)
			}
			svc.bgWG.Wait()
			labelled, e := svc.VersionSlots(local, req, core.MaxVariants, true)
			if e != nil || !reflect.DeepEqual(labelled, warm) {
				t.Fatalf("local labels differ: %v", e)
			}
			for _, v := range warm[1:] {
				if v.Release.ID == v.ID {
					continue
				} // an unavailable configured reservation
				selected := req
				selected.Prefer = v.ID
				result, e := svc.Resolve(ctx, selected)
				if e != nil || !result.MatchesVersion(v.ID) {
					t.Fatalf("slot admission %s: %v", v.Label, e)
				}
				break
			}
			// An older client can still submit an absent selector, which safely
			// falls back to normal ranking without a selector receipt.
			missing := versionSlot{Kind: "tier", Height: 480, Source: "remux"}.id()
			selected := req
			selected.Prefer = missing
			result, e := svc.Resolve(ctx, selected)
			if e != nil || result == nil || result.VersionSelector != "" {
				t.Fatalf("missing fallback: %v", e)
			}
		})
	}
	t.Run("higher slot with a delivery ceiling", func(t *testing.T) {
		cfg := testCfg()
		cfg.Quality.Rules = nil
		cfg.Resolver.AlternativesPerResolution = true
		cfg.Resolver.OfferHigherVersions = true
		idx := &fakeIndexer{releases: []core.Release{rel("high", "The.Signal.1999.2160p.WEB-DL.HEVC.DDP5.1-GRP", 20000)}}
		svc := New(idx, fakeHealth{}, nil, cfg, Options{})
		defer svc.Close()
		req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), PreferredOnly: true}
		slots, err := svc.VersionSlots(context.Background(), req, core.MaxVariants, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range slots {
			slot, _ := parseVersionSlot(v.ID)
			if slot.Height == 2160 {
				req.Prefer = v.ID
				break
			}
		}
		if req.Prefer == "" {
			t.Fatal("owner-enabled higher tier missing")
		}
		res, err := svc.Resolve(context.Background(), req)
		if err != nil || !res.MatchesVersion(req.Prefer) || res.Release.ID != "high" {
			t.Fatalf("higher tier: %+v %v", res, err)
		}
		req.Client.MaxHeight = 1080
		res, err = svc.Resolve(context.Background(), req)
		if err != nil || !res.MatchesVersion(req.Prefer) || res.Release.ID != "high" {
			t.Fatalf("delivery ceiling displaced selected source: %+v %v", res, err)
		}
	})

}

// Menu labels, reservation and admission must share the same Auto identity as
// discovery changes, whether Auto is fresh, remembered, or owner-pinned.
func TestVersionSlotSourceAgreement(t *testing.T) {
	for _, mode := range []string{"fresh", "remembered", "pinned"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testCfg()
			cfg.Quality.Rules = nil
			cfg.Quality.Default, cfg.Quality.DefaultAway = "4K", "4K"
			cfg.Resolver.AlternativesPerResolution = true
			cfg.Resolver.OfferHigherVersions = true
			releases := []core.Release{
				rel("high", "The.Signal.1999.2160p.WEB-DL.HEVC.DDP5.1-GRP", 20000),
				rel("hd", "The.Signal.1999.1080p.WEB-DL.H.264.DDP5.1-GRP", 8000),
			}
			svc := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, cfg, Options{})
			defer svc.Close()
			ctx := context.Background()
			req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
			primeSearchCache(t, svc, req.Client)
			if mode == "remembered" {
				req.PlayedRelease = "hd"
			}
			if mode == "pinned" {
				pinned, _ := svc.LookupRelease("hd")
				if _, err := svc.Pin(ctx, req.Title.Key, "", pinned, ""); err != nil {
					t.Fatal(err)
				}
				req.PlayedRelease = "high" // a pin wins over previous playback
			}
			versions, err := svc.VersionSlots(ctx, req, core.MaxVariants, true)
			if err != nil {
				t.Fatal(err)
			}
			wantAuto := "high"
			if mode != "fresh" {
				wantAuto = "hd"
			}
			if versions[0].Release.ID != wantAuto {
				t.Fatalf("Auto = %s, want %s", versions[0].Release.ID, wantAuto)
			}
			for _, version := range versions {
				if version.Release.ID == version.ID {
					continue
				}
				pick := req
				pick.Prefer, pick.PreferredOnly = version.ID, true
				got, err := svc.Resolve(ctx, pick)
				if err != nil || got == nil || got.Release.ID != version.Release.ID || !got.MatchesVersion(version.ID) {
					t.Fatalf("menu %s (%s) admitted %+v: %v", version.Label, version.Release.ID, got, err)
				}
			}
			if mode != "fresh" && versions[1].Release.ID != "high" {
				t.Fatalf("4K source consumed by Auto: %+v", versions[1])
			}
		})
	}
}

func TestRecentAutoPreviewDoesNotReplacePlayedRelease(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	ctx := context.Background()
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
	dec := decideProfile(svc.qualityCfg(), req.Client, nil, titleTarget(req.Title, svc.membershipFor(ctx, req.Title)))
	older := withParsed(rel("older", "The.Signal.1999.1080p.WEB-DL.H.264.DDP5.1-GRP", 8000))
	playing := withParsed(rel("playing", "The.Signal.1999.2160p.WEB-DL.HEVC.DDP5.1-GRP", 20000))
	svc.RecordDeliveredAuto(ctx, req, &core.Resolution{Release: older})
	versions := []core.ReleaseVariant{{Auto: true, ID: core.KindAutoVersionID, Label: autoLabel(playing), Release: playing}}
	ranked := []candidate{{rel: playing}, {rel: older}}
	rankedReq := req
	rankedReq.Client = dec.caps

	if got := svc.presentResolvedAuto(ctx, req, versions); got[0].Release.ID != older.ID {
		t.Fatalf("detail Auto = %s, want recent pick %s", got[0].Release.ID, older.ID)
	}
	if got := svc.selectedSlotAuto(t.Context(), rankedReq, dec.profile, ranked); got.ID != older.ID {
		t.Fatalf("detail Auto candidate = %s, want recent pick %s", got.ID, older.ID)
	}

	req.PlayedRelease, rankedReq.PlayedRelease = playing.ID, playing.ID
	if got := svc.presentResolvedAuto(ctx, req, versions); got[0].Release.ID != playing.ID || got[0].Label != autoLabel(playing) {
		t.Fatalf("played Auto = %s (%q), want %s (%q)", got[0].Release.ID, got[0].Label, playing.ID, autoLabel(playing))
	}
	if got := svc.selectedSlotAuto(t.Context(), rankedReq, dec.profile, ranked); got.ID != "" {
		t.Fatalf("recent Auto candidate %s overrides the played-source slot rules", got.ID)
	}
}

func TestColdVersionSlotsPlaceholderHasNoPresumedAudioLanguage(t *testing.T) {
	cfg := testCfg()
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
	defer svc.Close()
	title := matrixTitle()
	title.Language = "en"
	slots, err := svc.VersionSlots(context.Background(), core.ResolveRequest{Title: title, Client: appleTVCaps()}, core.MaxVariants, false)
	if err != nil || len(slots) == 0 {
		t.Fatalf("cold VersionSlots = %d, %v", len(slots), err)
	}
	for i, slot := range slots {
		if !slot.Info.Estimated {
			t.Fatalf("slot %d not estimated: %+v", i, slot.Info)
		}
		if !slot.Auto {
			if !core.IsExplicitVersionSlotSelector(slot.ID) || slot.Release.ID != slot.ID ||
				slot.Info.BitrateKbps != 0 || slot.Info.Container != "" || len(slot.Info.Streams) != 0 {
				t.Fatalf("slot %d should keep its selector without claiming file facts: %+v", i, slot)
			}
			continue
		}
		var audio *core.StreamInfo
		for j := range slot.Info.Streams {
			if slot.Info.Streams[j].Type == "audio" {
				audio = &slot.Info.Streams[j]
				break
			}
		}
		if audio == nil {
			t.Fatalf("slot %d missing placeholder audio stream: %+v", i, slot.Info.Streams)
		}
		if audio.Language != "" {
			t.Fatalf("slot %d cold placeholder claimed audio language %q, want empty", i, audio.Language)
		}
	}
}

func TestVersionSlotsExplicitNonAutoPlayStaysInOwnSlot(t *testing.T) {
	ctx := context.Background()
	cfg := testCfg()
	cfg.Resolver.SameQualityAlternatives = 0
	cfg.Resolver.OfferHigherVersions = true
	cfg.Resolver.AlternativesPerResolution = true
	cfg.Quality.Default = "hd"
	cfg.Quality.Profiles = []core.QualityProfile{{Name: "hd", MaxHeight: 1080}}

	rels := []core.Release{
		rel("rel-1080", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-FLUX", 4096),
		rel("rel-4k-a", "The.Signal.1999.2160p.WEB-DL.DV.DDP5.1.HEVC-TOP", 9216),
		rel("rel-4k-b", "The.Signal.1999.2160p.WEB-DL.HDR10.DDP5.1.HEVC-SECOND", 8192),
	}
	idx := &fakeIndexer{releases: rels}
	db := store.OpenTest(t)
	svc := New(idx, fakeHealth{}, db, cfg, Options{})
	defer svc.Close()

	user := &core.User{ID: 7, Username: "viewer"}
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), User: user}
	primeSearchCache(t, svc, req.Client)

	slot4K := versionSlot{Kind: "tier", Height: 2160}.id()

	// Explicit non-Auto play of rel-4k-b (<5%, no remembered choice):
	// Auto stays on rel-1080, 4K stays pinned to rel-4k-b (not refilled with rel-4k-a).
	playedReq := req
	playedReq.PlayedRelease = "rel-4k-b"
	playedReq.PlayedSelector = slot4K
	playedReq.PlayedReleaseRecord = &rels[2]
	slots, err := svc.VersionSlots(ctx, playedReq, core.MaxVariants, true)
	if err != nil || len(slots) < 2 {
		t.Fatalf("VersionSlots = %d, %v", len(slots), err)
	}
	if slots[0].Release.ID != "rel-1080" {
		t.Fatalf("Auto was hijacked by explicit 4K pick: got %s, want rel-1080", slots[0].Release.ID)
	}
	var got4K string
	for _, s := range slots[1:] {
		if s.ID == slot4K {
			got4K = s.Release.ID
		}
	}
	if got4K != "rel-4k-b" {
		t.Fatalf("4K slot refilled with %q, want played release rel-4k-b", got4K)
	}
	pick := playedReq
	pick.Prefer, pick.PreferredOnly = slot4K, true
	if res, err := svc.Resolve(ctx, pick); err != nil || res == nil || res.Release.ID != "rel-4k-b" {
		t.Fatalf("Resolve(slot4K) = %+v, %v; want rel-4k-b", res, err)
	}

	// Cold search cache with PlayedReleaseRecord still keeps rel-4k-b in 4K slot.
	svcCold := New(&fakeIndexer{}, fakeHealth{}, db, cfg, Options{})
	defer svcCold.Close()
	coldSlots, err := svcCold.VersionSlots(ctx, playedReq, core.MaxVariants, true)
	if err != nil {
		t.Fatalf("cold VersionSlots: %v", err)
	}
	var cold4K string
	for _, s := range coldSlots {
		if s.ID == slot4K {
			cold4K = s.Release.ID
		}
	}
	if cold4K != "rel-4k-b" {
		t.Fatalf("cold 4K slot = %q, want rel-4k-b", cold4K)
	}

	// Remembering the 4K pick leaves Auto within the 1080p profile.
	// The active 4K slot still represents the release the viewer picked.
	if err := svc.RecordViewerChoice(ctx, user.ID, req.Title, slot4K, rels[2], nil); err != nil {
		t.Fatal(err)
	}
	remSlots, err := svc.VersionSlots(ctx, playedReq, core.MaxVariants, true)
	if err != nil || len(remSlots) == 0 {
		t.Fatalf("remembered VersionSlots = %d, %v", len(remSlots), err)
	}
	if remSlots[0].Remembered || remSlots[0].Release.ID != "rel-1080" {
		t.Fatalf("Auto after remembered choice = %q (remembered=%v), want rel-1080", remSlots[0].Release.ID, remSlots[0].Remembered)
	}
	if i := slices.IndexFunc(remSlots, func(v core.ReleaseVariant) bool { return v.ID == slot4K }); i < 0 || remSlots[i].Release.ID != "rel-4k-b" {
		t.Fatal("4K slot should still represent the selected release")
	}
	if res, err := svc.Resolve(ctx, req); err != nil || res == nil || res.Release.ID != "rel-1080" {
		t.Fatalf("Resolve(Auto) after remembered 4K = %+v, %v; want rel-1080", res, err)
	}
}

type detailReadIndexer struct {
	*fakeIndexer
	block func(context.Context)
}

func (i *detailReadIndexer) NativeLocalFileReleases(ctx context.Context, _ core.SearchRequest) []core.Release {
	i.block(ctx)
	return nil
}

func TestDetailVariantRefreshSignalsCompletion(t *testing.T) {
	for _, protocol := range []core.Protocol{"vela", "plex"} {
		t.Run(string(protocol), func(t *testing.T) {
			started := make(chan struct{}, 1)
			release := make(chan struct{})
			block := func(ctx context.Context) {
				if core.LocalResponse(ctx) {
					return
				}
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			indexer := &detailReadIndexer{fakeIndexer: &fakeIndexer{}, block: block}
			opts := Options{}
			if protocol == "plex" {
				indexer.block = func(context.Context) {}
				opts.SavedVersionCandidates = func(ctx context.Context, _ *core.Title) []core.Release {
					block(ctx)
					return nil
				}
			}
			svc := New(indexer, fakeHealth{}, nil, testCfg(), opts)
			defer svc.Close()
			var work lifecycle.Activity
			ctx, cancel := context.WithTimeout(perftrace.WithBackgroundWork(core.WithLocalResponse(t.Context()), &work), 5*time.Second)
			defer cancel()
			req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
			req.Client.Protocol = protocol
			if _, err := svc.VersionSlots(ctx, req, core.MaxVariants, true); err != nil {
				t.Fatal(err)
			}
			cancel()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("version refresh did not reach the background read")
			}
			idle := work.Idle()
			if idle == nil {
				t.Fatal("blocked version refresh reported idle")
			}
			close(release)
			select {
			case <-idle:
			case <-time.After(6 * time.Second):
				t.Fatal("version refresh did not drain")
			}
			svc.bgMu.Lock()
			active := svc.detailVariantWorkers
			svc.bgMu.Unlock()
			if active != 0 {
				t.Fatalf("completion signaled with %d active workers", active)
			}
		})
	}
}

func TestColdDetailSlotsReadProbeFromCachedSearch(t *testing.T) {
	ctx := context.Background()
	svc := New(&fakeIndexer{releases: variantReleases()}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	title := matrixTitle()
	req := core.ResolveRequest{Title: title, Client: appleTVCaps()}
	primeSearchCache(t, svc, req.Client)
	if _, err := svc.VersionSlots(ctx, req, core.MaxVariants, true); err != nil {
		t.Fatal(err)
	}
	svc.SetProbedMedia(func(core.Release) (core.MediaInfo, bool) {
		return core.MediaInfo{Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264"},
			{Index: 4, Type: "subtitle", Codec: "ass"},
		}}, true
	})
	list, err := svc.VersionSlots(ctx, req, core.MaxVariants, false)
	if err != nil || len(list) == 0 || list[0].Info.Estimated {
		t.Fatalf("list did not refresh the cached menu with the available probe: %v", err)
	}
	svc.InvalidateDetailVariants()
	cached, err := svc.VersionSlots(core.WithColdDetail(core.WithLocalResponse(ctx), title.Key), req, core.MaxVariants, true)
	if err != nil || len(cached) == 0 || cached[0].Info.Estimated || len(cached[0].Info.Streams) != 2 {
		t.Fatalf("first detail did not use the cached probe: %v", err)
	}
}

func TestColdDetailReturnsSlotsDuringLargePoolRanking(t *testing.T) {
	ctx := context.Background()
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	title := matrixTitle()
	req := core.ResolveRequest{Title: title, Client: appleTVCaps()}
	var pool []core.Release
	for i := range 40 {
		release := variantReleases()[0]
		release.ID = fmt.Sprintf("release-%d", i)
		pool = append(pool, release)
	}
	svc.storeSearchCachePrivate(ctx, searchRequestFor(title), pool, nil)
	probes := make(chan struct{}, 1)
	releaseProbe := make(chan struct{})
	defer close(releaseProbe)
	svc.SetProbedMedia(func(core.Release) (core.MediaInfo, bool) {
		select {
		case probes <- struct{}{}:
		default:
		}
		<-releaseProbe
		return core.MediaInfo{}, false
	})
	cold := core.WithColdDetail(core.WithLocalResponse(ctx), title.Key)
	result := make(chan []core.ReleaseVariant, 1)
	go func() {
		variants, _ := svc.VersionSlots(cold, req, core.MaxVariants, true)
		result <- variants
	}()
	select {
	case variants := <-result:
		if len(variants) == 0 || !variants[0].Auto || variants[0].Release.ID != variants[0].ID {
			t.Fatalf("expected Auto slot before background ranking finishes, got %+v", variants)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("detail request waited for a large release pool")
	}
	select {
	case <-probes:
	case <-time.After(2 * time.Second):
		t.Fatal("background worker did not rank the cached releases")
	}
}

func TestSearchRefreshInvalidatesOnlyMatchingDetailSlots(t *testing.T) {
	ctx := context.Background()
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	title := matrixTitle()
	other := *title
	other.Key = core.MovieKey(1234)
	other.Title = "Another Movie"
	other.IDs = core.IDs{TMDB: 1234}
	req := core.ResolveRequest{Title: title, Client: appleTVCaps()}
	otherReq := core.ResolveRequest{Title: &other, Client: req.Client}
	versions := []core.ReleaseVariant{{ID: "auto", Release: variantReleases()[0]}}
	svc.cacheDetailVariants(req, core.MaxVariants, true, versions)
	svc.cacheDetailVariants(otherReq, core.MaxVariants, true, versions)
	svc.storeSearchCachePrivate(ctx, searchRequestFor(title), nil, nil)
	key, err := svc.detailVariantKey(req, core.MaxVariants, true)
	if err != nil {
		t.Fatal(err)
	}
	if svc.detailVariants[key] != nil {
		t.Fatal("stale detail labels survived a search refresh")
	}
	otherKey, err := svc.detailVariantKey(otherReq, core.MaxVariants, true)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := svc.detailVariantRead(context.Background(), otherReq, core.MaxVariants, otherKey, svc.detailSearchExpiry(context.Background(), otherReq))
	if err != nil || len(got) != 1 || got[0].Release.ID != versions[0].Release.ID {
		t.Fatalf("refresh evicted an unrelated detail snapshot: %+v, %v", got, err)
	}
}

func TestDetailVariantCacheIgnoresVolatileTitleFieldsAndRefreshKeepsConcrete(t *testing.T) {
	ctx := context.Background()
	cfg := testCfg()
	cfg.Resolver.SameQualityAlternatives = 1
	cfg.Resolver.OfferHigherVersions = true
	idx := &fakeIndexer{releases: variantReleases()}
	svc := New(idx, fakeHealth{}, nil, cfg, Options{})
	defer svc.Close()

	baseTitle := matrixTitle()
	req := core.ResolveRequest{Title: baseTitle, Client: appleTVCaps()}
	primeSearchCache(t, svc, req.Client)

	warm, err := svc.VersionSlots(ctx, req, core.MaxVariants, true)
	if err != nil || len(warm) < 2 || warm[0].Release.ID == warm[0].ID {
		t.Fatalf("warm VersionSlots = %+v, %v", warm, err)
	}

	// Non-ranking presentation/enrichment fields on Title must not bust the detail-variant cache.
	mutated := *baseTitle
	mutated.Summary = "Updated synopsis after enrichment"
	mutated.UpdatedAt = time.Now().Add(time.Minute)
	mutated.Rating = 9.1
	mutated.Popularity = 1234.5
	req2 := core.ResolveRequest{Title: &mutated, Client: appleTVCaps()}
	localCtx := core.WithLocalResponse(ctx)

	got, err := svc.VersionSlots(localCtx, req2, core.MaxVariants, true)
	if err != nil || len(got) != len(warm) || got[0].Release.ID != warm[0].Release.ID {
		t.Fatalf("volatile Title fields missed concrete cache: got %+v, want %s", got, warm[0].Release.ID)
	}

	// RefreshDetailVariants marks stale without wiping concrete releases back
	// to cold placeholders on the immediately following LocalResponse read.
	svc.RefreshDetailVariants()
	stale, err := svc.VersionSlots(localCtx, req2, core.MaxVariants, true)
	if err != nil || len(stale) != len(warm) || stale[0].Release.ID != warm[0].Release.ID {
		t.Fatalf("RefreshDetailVariants dropped back to placeholders: got %+v, want %s", stale, warm[0].Release.ID)
	}
}

func TestPickedTierSlotFailsOverWithinTierAndStepsDownNeverUp(t *testing.T) {
	ctx := context.Background()
	slot1080 := versionSlot{Kind: "tier", Height: 1080}.id()

	newCfg := func() config.Config {
		cfg := testCfg()
		cfg.Quality.Rules = nil
		cfg.Quality.Default, cfg.Quality.DefaultAway = "4K", "4K"
		cfg.Resolver.AlternativesPerResolution = true
		cfg.Resolver.SameQualityAlternatives = 1
		return cfg
	}

	rels := []core.Release{
		rel("uhd1", "The.Signal.1999.2160p.WEB-DL.DV.DDP5.1.HEVC-UHD", 20000),
		rel("hd1", "The.Signal.1999.1080p.BluRay.x265.DTS-HD.MA.5.1-DEAD1", 12000),
		rel("hd2", "The.Signal.1999.1080p.BluRay.x264.DDP5.1-DEAD2", 10000),
		rel("hd3", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GOOD1", 8000),
		rel("hd4", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GOOD2", 7500),
		rel("sd1", "The.Signal.1999.720p.BluRay.x264-SD1", 4000),
	}

	t.Run("cold remux pick preserves its source and height on every frontend", func(t *testing.T) {
		cfg := newCfg()
		cfg.Quality.Default, cfg.Quality.DefaultAway = "1080p", "1080p"
		cfg.Resolver.OfferHigherVersions = true
		cfg.Resolver.AlternativesPerSource = true
		remux := rel("remux", "The.Signal.1999.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-GRP", 13000)
		releases := append(slices.Clone(rels[1:]), remux, rel("uhd1", "The.Signal.1999.2160p.WEB-DL.HEVC.DDP5.1-GRP", 20000))
		svc := New(&fakeIndexer{releases: releases}, fakeHealth{unhealthy: map[string]bool{"remux": true}}, nil, cfg, Options{})
		defer svc.Close()
		for _, protocol := range []string{"plex", "jellyfin", "emby", "vela"} {
			t.Run(protocol, func(t *testing.T) {
				caps := appleTVCaps()
				caps.Protocol = core.Protocol(protocol)
				req := core.ResolveRequest{Title: matrixTitle(), Client: caps}
				if auto, err := svc.Resolve(ctx, req); err != nil || auto == nil || auto.Release.Info.Height != 1080 {
					t.Fatalf("Auto = %+v, %v; want 1080p", auto, err)
				}
				req.Prefer = versionSlot{Kind: "tier", Height: 2160, Source: "web"}.id()
				req.PreferredOnly = true
				if higher, err := svc.Resolve(ctx, req); err != nil || higher == nil || higher.Release.ID != "uhd1" {
					t.Fatalf("explicit 4K = %+v, %v; want uhd1", higher, err)
				}
				req.Prefer = versionSlot{Kind: "tier", Height: 1080, Source: "remux"}.id()
				// A Plex row names its file (the menu's Remux, bound from the
				// cached search as an issued list binds it), so a failed pick
				// reports that version as unavailable; elsewhere the slot
				// finds no copy.
				want := core.ErrNotAvailable
				if protocol == "plex" {
					want = core.ErrVersionUnavailable
				}
				if wrong, err := svc.Resolve(ctx, req); wrong != nil || !errors.Is(err, want) {
					t.Fatalf("unavailable Remux = %+v, %v; want %v", wrong, err, want)
				}
			})
		}
	})

	t.Run("same-tier failover skips dead copies and keeps slot receipt", func(t *testing.T) {
		svc := New(&fakeIndexer{releases: rels}, fakeHealth{unhealthy: map[string]bool{"hd1": true, "hd2": true}}, nil, newCfg(), Options{})
		defer svc.Close()

		req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), Prefer: slot1080}
		res, err := svc.Resolve(ctx, req)
		if err != nil || res == nil {
			t.Fatalf("Resolve(slot1080) = %+v, %v", res, err)
		}
		if res.Release.ID != "hd3" || !res.MatchesVersion(slot1080) || res.QualityFallback != "" {
			t.Fatalf("got rel=%q selector=%q fallback=%q, want hd3 fulfilling %q", res.Release.ID, res.VersionSelector, res.QualityFallback, slot1080)
		}
		if !slices.Contains(res.FailedReleases, "hd1") || !slices.Contains(res.FailedReleases, "hd2") {
			t.Fatalf("FailedReleases = %v, want hd1 and hd2", res.FailedReleases)
		}
		for _, alt := range res.Alternates {
			if alt.Info.Height != 1080 {
				t.Fatalf("alternate %s has height %d, want only 1080p same-slot alternates", alt.ID, alt.Info.Height)
			}
		}

		// Exact concrete release pick still fails closed on a dead release.
		exactReq := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), Prefer: "hd1", PreferredOnly: true}
		if got, err := svc.Resolve(ctx, exactReq); !errors.Is(err, core.ErrNotAvailable) || got != nil {
			t.Fatalf("exact dead pick = %+v, %v; want ErrNotAvailable", got, err)
		}
	})

	t.Run("exhausted tier steps down to nearest lower tier and surfaces fallback", func(t *testing.T) {
		svc := New(&fakeIndexer{releases: rels}, fakeHealth{unhealthy: map[string]bool{
			"hd1": true, "hd2": true, "hd3": true, "hd4": true,
		}}, nil, newCfg(), Options{})
		defer svc.Close()

		req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), Prefer: slot1080}
		res, err := svc.Resolve(ctx, req)
		if err != nil || res == nil {
			t.Fatalf("Resolve(slot1080 step-down) = %+v, %v", res, err)
		}
		if res.Release.ID != "sd1" {
			t.Fatalf("step-down release = %q, want sd1 (720p), never 4K uhd1", res.Release.ID)
		}
		if res.VersionSelector != "" {
			t.Fatalf("step-down VersionSelector = %q, want empty", res.VersionSelector)
		}
		if res.QualityFallback == "" {
			t.Fatal("step-down must surface QualityFallback")
		}
		if trace, ok := svc.LatestDecision(matrixTitle().Key); !ok || trace.QualityFallback == "" {
			t.Fatalf("LatestDecision QualityFallback missing: ok=%v trace=%+v", ok, trace)
		}
	})

	t.Run("Vela gets a localization code after stepping down from 4K", func(t *testing.T) {
		svc := New(&fakeIndexer{releases: rels}, fakeHealth{unhealthy: map[string]bool{"uhd1": true}}, nil, newCfg(), Options{})
		defer svc.Close()

		caps := appleTVCaps()
		caps.Protocol = "vela"
		slot4K := versionSlot{Kind: "tier", Height: 2160}.id()
		res, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: caps, Prefer: slot4K})
		if err != nil || res == nil || res.Release.Info.Height != 1080 || res.AutoSelectionReason != core.AutoSourceBelow4K ||
			res.QualityFallback == "" || res.MatchesVersion(slot4K) {
			t.Fatalf("Resolve(Vela 4K step-down) = %+v, %v", res, err)
		}
	})

	t.Run("exhausted tier with no lower tier never climbs up to 4K", func(t *testing.T) {
		noLower := []core.Release{
			rel("uhd1", "The.Signal.1999.2160p.WEB-DL.DV.DDP5.1.HEVC-UHD", 20000),
			rel("hd1", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-DEAD1", 8000),
		}
		svc := New(&fakeIndexer{releases: noLower}, fakeHealth{unhealthy: map[string]bool{"hd1": true}}, nil, newCfg(), Options{})
		defer svc.Close()

		req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), Prefer: slot1080}
		res, err := svc.Resolve(ctx, req)
		if !errors.Is(err, core.ErrNotAvailable) || res != nil {
			t.Fatalf("exhausted tier with only 4K left = %+v, %v; want ErrNotAvailable (never 4K)", res, err)
		}
	})
}

func TestCappedVersionSlotUsesEarlierTimeoutNZB(t *testing.T) {
	cfg := testCfg()
	cfg.Quality.Rules = nil
	cfg.Quality.Default, cfg.Quality.DefaultAway = "4K", "4K"
	cfg.Resolver.AlternativesPerResolution = true
	cfg.Resolver.SameQualityAlternatives = 1
	releases := []core.Release{
		rel("uhd", "The.Signal.1999.2160p.WEB-DL.DV.DDP5.1.HEVC-UHD", 20000),
		rel("hd", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-HD", 8000),
	}
	health := timeoutHealth(map[string]error{"hd": context.DeadlineExceeded})
	for i := range maxHealthAttempts + 1 {
		id := fmt.Sprintf("sd%d", i)
		releases = append(releases, rel(id, "The.Signal.1999.720p.BluRay.x264-"+id, 4000))
		health.failure[id] = errHealthBudget
	}
	indexer := fetchFailIndexer{fakeIndexer: &fakeIndexer{releases: releases}, fail: map[string]error{}}
	s := New(indexer, health, nil, cfg, Options{})
	defer s.Close()
	slot := versionSlot{Kind: "tier", Height: 1080}.id()
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), Prefer: slot}
	_, err := s.Resolve(t.Context(), req)
	var prior *core.ValidationContinuation
	if !errors.As(err, &prior) || string(prior.NZBs["hd"]) != "nzb:hd" {
		t.Fatalf("first capped slot pass = %v, want the earlier timeout NZB", err)
	}

	// The next pass hits its validation cap before it can fetch the HD NZB.
	indexer.fail["hd"] = errHealthBudget
	if res, err := s.Resolve(core.WithValidationPass(t.Context(), prior, false), req); res != nil || !errors.Is(err, core.ErrMoreCandidates) {
		t.Fatalf("intermediate pass = %+v, %v, want the cap error", res, err)
	}
	res, err := s.Resolve(core.WithValidationPass(t.Context(), prior, true), req)
	if err != nil || res == nil || res.Release.ID != "hd" || !res.MatchesVersion(slot) {
		t.Fatalf("final pass = %+v, %v, want the carried HD slot pick", res, err)
	}
	assertUnverifiedPlay(t, s, res, "hd")
}

func TestVersionSlotHonorsIssuedReleaseAfterRerank(t *testing.T) {
	shown := rel("issued", "The.Signal.1999.1080p.BDRemux.DV.HEVC.Eng.Jpn.DDP-GRP", 17000)
	equivalent := rel("equivalent", "The.Signal.1999.1080p.WEB-DL.DV.HEVC.Jpn.DDP-PEER", 5000)
	for _, tc := range []struct {
		name     string
		want     string
		protocol core.Protocol
	}{
		{"issued release opens first", shown.ID, ""},
		{"equivalent release preserves selected audio", equivalent.ID, ""},
		{"no equivalent release", "", ""},
		{"Vela retries an equivalent release from its issued handle", equivalent.ID, "vela"},
		{"Vela keeps the issued label when no equivalent release is available", "", "vela"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			cfg.Quality.Rules = nil
			cfg.Quality.Default, cfg.Quality.DefaultAway = "4K", "4K"
			cfg.Resolver.AlternativesPerResolution = true
			cfg.Resolver.OfferHigherVersions = true
			releases := []core.Release{
				rel("lower", "The.Signal.1999.720p.WEB-DL.DV.HEVC.Jpn.DDP-LOW", 3000),
				rel("higher", "The.Signal.1999.2160p.WEB-DL.DV.HEVC.Jpn.DDP-HIGH", 21000),
				rel("hdr10", "The.Signal.1999.1080p.WEB-DL.HDR10.HEVC.Jpn.DDP-HDR", 7000),
				rel("english", "The.Signal.1999.1080p.WEB-DL.DV.HEVC.Eng.DDP-ENG", 6000),
				rel("multi", "The.Signal.1999.1080p.WEB-DL.DV.HEVC.MULTi.DDP-MULTI", 5500),
			}
			if tc.want != "" {
				releases = append(releases, equivalent)
			}
			health := fakeHealth{}
			if tc.want != shown.ID {
				health.unhealthy = map[string]bool{shown.ID: true}
			}
			svc := New(&fakeIndexer{releases: releases}, health, nil, cfg, Options{})
			defer svc.Close()
			caps := appleTVCaps()
			caps.Protocol = tc.protocol
			req := core.ResolveRequest{Title: matrixTitle(), Client: caps, Prefer: versionSlot{Kind: "tier", Height: 1080}.id()}
			offer := core.ReleaseVariant{Release: shown, Label: "1080p Dolby Vision Remux"}
			ctx := core.WithVersionVariantOffer(t.Context(), req.Prefer, offer, "ja")
			if tc.want != shown.ID {
				// An exact retry may use only the listed tier, even when
				// the surface originally issued a concrete release handle.
				req.Prefer, req.PreferredOnly, req.Exclude = core.VersionCopySelector, true, []string{shown.ID}
				ctx = core.WithPlaybackVersionOffer(t.Context(), req.Prefer, core.VersionOffer{
					Release: shown, Label: offer.Label, AudioLanguage: "ja", SameTier: true,
				})
			}
			result, err := svc.Resolve(ctx, req)
			if tc.want == "" {
				var unavailable *core.PickedVersionError
				if result != nil || !errors.As(err, &unavailable) || unavailable.Label != offer.Label {
					t.Fatalf("admitted %+v, want unavailable error naming %q, got %v", result, offer.Label, err)
				}
				return
			}
			if err != nil || result == nil || result.Release.ID != tc.want || !result.MatchesVersion(req.Prefer) {
				t.Fatalf("admitted %+v, want %s behind the issued slot, err %v, traces %+v", result, tc.want, err, svc.Traces())
			}
			for _, alt := range result.Alternates {
				if alt.ID != equivalent.ID {
					t.Fatalf("non-equivalent alternate returned for playback: %s", alt.ID)
				}
			}
		})
	}
}

// NV-1: when ranking fills the menu without the played release (here the
// 4K tier goes to a different release), a cold read must still carry the
// played/Auto release as a filled row instead of only placeholders and
// other estimated slots.
// Cycle 5 Item 2: the played release must appear even when the bounded
// menu is completely filled and slot0 is already probed — the pick
// injection has no empty slot to give it, so the concrete row is appended
// instead of silently vanishing until a later warm read.
func TestVersionSlotsPlayedReleaseAppendedWhenMenuFull(t *testing.T) {
	ctx := context.Background()
	cfg := testCfg()
	cfg.Resolver.SameQualityAlternatives = 0
	cfg.Resolver.OfferHigherVersions = true
	cfg.Resolver.AlternativesPerResolution = true
	cfg.Quality.Default = "hd"
	cfg.Quality.Profiles = []core.QualityProfile{{Name: "hd", MaxHeight: 1080}}

	rels := []core.Release{
		rel("rel-1080", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-FLUX", 4096),
		rel("rel-4k-a", "The.Signal.1999.2160p.WEB-DL.DV.DDP5.1.HEVC-TOP", 9216),
		// Same size as rel-4k-a: slot picks dedupe it out behind rel-4k-a.
		rel("rel-4k-b", "The.Signal.1999.2160p.WEB-DL.HDR10.DDP5.1.HEVC-SECOND", 9216),
	}
	db := store.OpenTest(t)
	idx := &fakeIndexer{releases: rels[:2]}
	svc := New(idx, fakeHealth{}, db, cfg, Options{})
	defer svc.Close()
	// Slot0's pick is probed, so the older injection path (empty/unprobed
	// slot0) cannot rescue the played release.
	svc.SetProbedMedia(func(r core.Release) (core.MediaInfo, bool) {
		if r.ID != "rel-1080" {
			return core.MediaInfo{}, false
		}
		return core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
			{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
			{Type: "audio", Codec: "aac", Channels: 6},
		}}, true
	})

	user := &core.User{ID: 7, Username: "viewer"}
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), User: user}
	primeSearchCache(t, svc, req.Client)
	req.PlayedRelease = "rel-4k-b"
	req.PlayedReleaseRecord = &rels[2]
	// Limit 2: Auto + the 4K tier, both filled by other releases.
	slots, err := svc.VersionSlots(ctx, req, 2, true)
	if err != nil || len(slots) == 0 {
		t.Fatalf("VersionSlots = %d, %v", len(slots), err)
	}
	found := false
	for _, s := range slots {
		if s.Release.ID == "rel-4k-b" {
			found = true
			if s.DisplayFacts == nil {
				t.Fatalf("appended played row carries no DisplayFacts: %+v", s)
			}
		}
	}
	if !found {
		t.Fatalf("full menu lost the played release: %+v", slots)
	}
}

func TestVersionSlotsColdPlayedReleaseStaysFilled(t *testing.T) {
	ctx := context.Background()
	cfg := testCfg()
	cfg.Resolver.SameQualityAlternatives = 0
	cfg.Resolver.OfferHigherVersions = true
	cfg.Resolver.AlternativesPerResolution = true
	cfg.Quality.Default = "hd"
	cfg.Quality.Profiles = []core.QualityProfile{{Name: "hd", MaxHeight: 1080}}

	rels := []core.Release{
		rel("rel-1080", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-FLUX", 4096),
		rel("rel-4k-a", "The.Signal.1999.2160p.WEB-DL.DV.DDP5.1.HEVC-TOP", 9216),
		rel("rel-4k-b", "The.Signal.1999.2160p.WEB-DL.HDR10.DDP5.1.HEVC-SECOND", 8192),
	}
	db := store.OpenTest(t)
	// The indexer offers rel-1080 and rel-4k-a only; rel-4k-b is known solely
	// as the release that played (its record), and ranking prefers rel-4k-a
	// for the 4K tier.
	idx := &fakeIndexer{releases: rels[:2]}
	svc := New(idx, fakeHealth{}, db, cfg, Options{})
	defer svc.Close()

	user := &core.User{ID: 7, Username: "viewer"}
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), User: user}
	primeSearchCache(t, svc, req.Client)
	// Auto play of rel-4k-b (no non-Auto selector).
	req.PlayedRelease = "rel-4k-b"
	req.PlayedReleaseRecord = &rels[2]
	slots, err := svc.VersionSlots(ctx, req, core.MaxVariants, true)
	if err != nil || len(slots) == 0 {
		t.Fatalf("VersionSlots = %d, %v", len(slots), err)
	}
	found := false
	for _, s := range slots {
		if s.Release.ID == "rel-4k-b" {
			found = true
		}
	}
	if !found {
		t.Fatalf("menu lost the played release: %+v", slots)
	}
}

func TestVersionCopyRetryUsesOriginalLanguageForUntaggedRelease(t *testing.T) {
	cfg := testCfg()
	cfg.Quality.Rules = nil
	cfg.Quality.Default, cfg.Quality.DefaultAway = "4K", "4K"
	shown := rel("missing", "The.Signal.1999.2160p.BDRemux.HDR10.HEVC.TrueHD-GRP", 42000)
	backup := rel("backup", "The.Signal.1999.2160p.WEB-DL.HDR10.HEVC.DDP-PEER", 17000)
	idx := &fakeIndexer{releases: []core.Release{
		shown,
		rel("lower", "The.Signal.1999.1080p.BDRemux.HDR10.HEVC.Eng-GRP", 27000),
		rel("wrong-hdr", "The.Signal.1999.2160p.BDRemux.DV.HEVC.Eng-GRP", 41000),
		rel("wrong-language", "The.Signal.1999.2160p.BDRemux.HDR10.HEVC.French-GRP", 40000),
		backup,
	}}
	svc := New(idx, fakeHealth{}, nil, cfg, Options{})
	defer svc.Close()
	title := matrixTitle()
	title.Language = "en"
	req := core.ResolveRequest{Title: title, Client: appleTVCaps(), Prefer: core.VersionCopySelector,
		PreferredOnly: true, Exclude: []string{shown.ID}}
	ctx := core.WithPlaybackVersionOffer(t.Context(), req.Prefer, core.VersionOffer{
		Release: shown, SameTier: true, AudioLanguage: "en",
	})
	result, err := svc.Resolve(ctx, req)
	if err != nil || result == nil || result.Release.ID != backup.ID || !result.MatchesVersion(req.Prefer) {
		t.Fatalf("copy retry = %+v, %v, want %s in the original version", result, err, backup.ID)
	}
}

func TestCachedVersionSlotRefreshesUnknownAudio(t *testing.T) {
	idx := &fakeIndexer{}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	title := matrixTitle()
	title.Language = ""
	req := core.ResolveRequest{Title: title, Client: appleTVCaps()}
	old := core.ReleaseVariant{
		ID: versionSlot{Kind: "auto"}.id(), Auto: true,
		Release: core.Release{ID: "old", Name: "Example.2025.1080p.WEB-DL.FRENCH.AAC"},
		Info: core.MediaInfo{Estimated: true, Streams: []core.StreamInfo{
			{Index: 1, Type: "audio", Codec: "aac", Language: "und", Default: true},
		}},
	}
	svc.cacheDetailVariants(req, core.MaxVariants, true, []core.ReleaseVariant{old})

	got, err := svc.VersionSlots(core.WithLocalResponse(t.Context()), req, core.MaxVariants, true)
	if err != nil || len(got) != 1 || !got[0].Info.Estimated {
		t.Fatalf("cached versions = %+v, %v", got, err)
	}
	if audio := got[0].Info.Streams[0]; audio.Language != "fr" || audio.Codec != "aac" || !audio.Default {
		t.Fatalf("refreshed track = %+v", audio)
	}
	if old.Info.Streams[0].Language != "und" || idx.searches.Load() != 0 {
		t.Fatal("serving an estimate mutated the cache input or searched for a release")
	}
}

func TestDetailAutoKeepsAnOfferedCopyUntilReplacementIsPlayable(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	req := core.ResolveRequest{Title: matrixTitle()}
	played := core.Release{ID: "played", Name: "Played.1080p.WEB-DL"}
	later := core.Release{ID: "later", Name: "Later.2160p.WEB-DL"}
	probed := core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
	previous := []core.ReleaseVariant{{Auto: true, Release: played, Info: probed}}
	svc.cacheDetailVariants(req, core.MaxVariants, false, previous)
	candidate := core.ReleaseVariant{Auto: true, Release: later, Availability: core.VersionCached, Info: core.MediaInfo{Estimated: true}}
	if got := svc.cacheDetailVariants(req, core.MaxVariants, false, []core.ReleaseVariant{candidate}); got[0].Release.ID != played.ID {
		t.Fatalf("an estimated replacement displaced %s: %s", played.ID, got[0].Release.ID)
	}
	candidate.Info = probed
	if got := svc.cacheDetailVariants(req, core.MaxVariants, false, []core.ReleaseVariant{candidate}); got[0].Release.ID != later.ID {
		t.Fatalf("a playable replacement was hidden behind %s", got[0].Release.ID)
	}
	req.PlayedRelease, req.PlayedReleaseRecord = played.ID, &played
	req.ResumePlayback = true
	resumeMenu := []core.ReleaseVariant{candidate}
	svc.presentResumeAuto(t.Context(), req, resumeMenu)
	if resumeMenu[0].Release.ID != played.ID || resumeMenu[0].AutoSelectionReason != core.AutoResumeSource {
		t.Fatalf("an in-progress viewer was shown a different release: %+v", resumeMenu[0])

	}
}
