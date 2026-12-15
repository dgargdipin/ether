package playback

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type preparedDeviceResolver struct {
	*fakeResolver
	ranker *resolver.Service
}

func (r preparedDeviceResolver) BetterPreparedReleases(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, primary *core.Resolution, probe core.MediaInfo) []core.Release {
	return r.ranker.BetterPreparedReleases(ctx, req, profile, primary, probe)
}

func TestPreparedAutoRanksRokuFitBeforeOpenAndAdoptsEchoedRelease(t *testing.T) {
	const runtime = 136 * time.Minute
	remux := mkv("uhd", 81<<30, runtime)
	remux.Height, remux.Codec, remux.DV = 2160, "hevc", true
	hd := mkv("hd", 3<<30, runtime)
	hd.BitrateKbps = 3200
	h := newHarness(t, []*fakeRelease{remux, hd}, []string{remux.ID, hd.ID})
	profile := core.QualityProfile{MaxHeight: 2160, AllowHDR: true, AllowDolbyVision: true}
	h.m.deps.SelectProfile = func(core.ClientCaps, *core.User, string) core.QualityProfile { return profile }
	ranker := resolver.New(nil, nil, nil, h.cfg, resolver.Options{})
	t.Cleanup(func() { _ = ranker.Close() })
	h.m.deps.Resolver = preparedDeviceResolver{h.resolver, ranker}
	for i, name := range []string{"The.Signal.1999.2160p.BluRay.REMUX.DV.HEVC-GRP", "The.Signal.1999.1080p.WEB-DL.H264-GRP"} {
		r := &h.resolver.candidates[i]
		r.Name, r.Info, r.Size = name, releaseparse.Parse(name), h.engine.releases[r.ID].Size
	}
	h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
		return []byte("nzb-" + r.ID), nil
	}
	caps := defaultCaps("roku")
	caps.Protocol, caps.Product, caps.Containers = "plex", "Plex for Roku", []string{"mkv"}
	warmCaps := caps
	warmCaps.MaxHeight, warmCaps.VideoCodecs, warmCaps.DolbyVision = 2160, []string{"h264", "hevc"}, true
	if !h.m.Prewarm(t.Context(), owner, movieKey, warmCaps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("warmup skipped")
	}
	waitWarm(t, h, owner.ID, caps.ClientID, movieKey)
	before := h.engine.openCount()
	prep, err := h.m.PrepareSurface(t.Context(), owner, movieKey, caps, core.KindAutoVersionID, false)
	if err != nil {
		t.Fatal(err)
	}
	if prep.Resolution.Release.ID != hd.ID {
		t.Fatalf("prepared %s, want %s", prep.Resolution.Release.ID, hd.ID)
	}
	h.engine.mu.Lock()
	opened := slices.Clone(h.engine.opens[before:])
	h.engine.mu.Unlock()
	if !slices.Equal(opened, []string{hd.ID}) {
		t.Fatalf("opened %v after prewarm, want just %s", opened, hd.ID)
	}
	if h.resolver.callCount() != 1 {
		t.Fatal("play repeated live discovery")
	}

	// The next request names the concrete release that preparation chose.
	part := sessions.PartSources{Playback: h.m}
	started, err := part.Prepare(t.Context(), owner, movieKey, caps, hd.ID, false, 0)
	if err != nil || started.ID != prep.ID || h.engine.openCount() != before+1 {
		t.Fatalf("echoed release rebuilt source: prepared=%s started=%v opens=%d err=%v", prep.ID, started, h.engine.openCount()-before, err)
	}
	opts := core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}
	if d := transcode.Decide(started.Info, caps, opts, transcode.Policy{}); d.Kind != core.DecisionDirectPlay {
		t.Fatalf("fitting H.264 should direct play: %+v", d)
	}
	caps.MaxHeight, caps.MaxBitrateKbps = 720, 4000
	if d := transcode.Decide(started.Info, caps, opts, transcode.Policy{}); !d.EncodesVideo(started.Info) {
		t.Fatalf("1080p must encode under the 720p limit: %+v", d)
	}
}

func TestRememberedSourceWithLowerBitrateCapDoesNotSearchAgain(t *testing.T) {
	release := mkv("hd", 2<<30, 2*time.Hour)
	release.BitrateKbps = 5000
	h := newHarness(t, []*fakeRelease{release}, []string{release.ID})
	ps := h.prepare(owner, movieKey, "roku")
	h.m.Stop(ps.ID)
	caps := defaultCaps("roku")
	caps.MaxBitrateKbps = 4000
	ps, err := h.m.Prepare(t.Context(), owner, movieKey, caps)
	if err != nil || ps.Resolution.Release.ID != release.ID || h.resolver.callCount() != 1 {
		t.Fatalf("remembered release = %v, resolves = %d, err = %v", ps, h.resolver.callCount(), err)
	}
}

type preparedVelaResolver struct {
	*fakeResolver
	recheck func(*core.Resolution) *core.Resolution
}

func (r preparedVelaResolver) RecheckPreparedAuto(_ context.Context, _ core.ResolveRequest, primary *core.Resolution) (*core.Resolution, error) {
	return r.recheck(primary), nil
}

func TestVelaReplayRechecksRememberedSourceAndRecordsSelection(t *testing.T) {
	const runtime = 136 * time.Minute
	sdr := mkv("sdr", 5<<30, runtime)
	dv := mkv("dv", 4<<30, runtime)
	dv.DV = true
	h := newHarness(t, []*fakeRelease{sdr, dv}, []string{sdr.ID, dv.ID})
	profile := core.QualityProfile{MaxHeight: 1080, AllowHDR: true, AllowDolbyVision: true}
	h.m.deps.SelectProfile = func(core.ClientCaps, *core.User, string) core.QualityProfile { return profile }
	for i, name := range []string{"The.Signal.1999.1080p.WEB-DL.H264-GRP", "The.Signal.1999.1080p.WEB-DL.DV.HEVC-GRP"} {
		r := &h.resolver.candidates[i]
		r.Name, r.Info = name, releaseparse.Parse(name)
	}
	caps := defaultCaps("vela-replay")
	caps.Protocol, caps.Product = "vela", "Vela"
	caps.VideoCodecs = []string{"h264", "hevc"}
	first, err := h.m.PrepareSurface(t.Context(), owner, movieKey, caps, "", false)
	if err != nil || first.Resolution.Release.ID != sdr.ID {
		t.Fatalf("initial play = %v, %v", first, err)
	}
	h.m.waitResumeSaves()
	rechecks := 0
	h.m.deps.Resolver = preparedVelaResolver{h.resolver, func(primary *core.Resolution) *core.Resolution {
		rechecks++
		if primary.Release.ID != sdr.ID {
			t.Fatalf("prepared source = %s, want %s", primary.Release.ID, sdr.ID)
		}
		return &core.Resolution{
			Title: movieKey, Release: h.resolver.candidates[1], NZB: []byte("nzb-dv"),
			SelectionDetail: "this release matched the device's HDR support and the active quality profile",
		}
	}}
	events := make(chan TimelineEvent, 32)
	h.m.deps.Timeline = func(ev TimelineEvent) { events <- ev }
	caps.DolbyVision = true
	second, err := h.m.PrepareSurface(t.Context(), owner, movieKey, caps, "", false)
	if err != nil || second.Resolution.Release.ID != dv.ID || rechecks != 1 {
		t.Fatalf("replay = %v, error = %v, rechecks = %d", second, err, rechecks)
	}
	for len(events) > 0 {
		ev := <-events
		if ev.SessionID == second.ID && ev.Kind == "source_selection" && ev.Message == "Selected Dolby Vision source" &&
			ev.Detail == second.Resolution.SelectionDetail {
			return
		}
	}
	t.Fatal("replay timeline did not include the Dolby Vision selection reason")
}

func TestLocalFirstKeepsPausedAutoSource(t *testing.T) {
	for _, protocol := range []core.Protocol{"plex", "jellyfin"} {
		t.Run(string(protocol), func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("fetched", 2<<30, 136*time.Minute)}, []string{"fetched"}, func(h *harness, _ *Options) {
				h.resolver.candidates[0].Protocol = core.ProtocolUsenet
			})
			caps := defaultCaps("paused-client")
			caps.Protocol = protocol
			ctx := t.Context()
			prepare := func() (*core.PlaySession, error) {
				if protocol == "plex" {
					return h.m.PrepareWithin(ctx, 0, owner, movieKey, caps, "", false)
				}
				return h.m.PrepareSurface(core.WithPlaybackDelivery(ctx), owner, movieKey, caps, "", false)
			}
			before, err := prepare()
			if err != nil {
				t.Fatal(err)
			}
			h.m.PlaybackProgress(owner.ID, caps.ClientID, movieKey, 5*time.Minute, "paused")
			after, err := prepare()
			if err != nil {
				t.Fatal(err)
			}
			if after.ID != before.ID {
				t.Fatalf("paused prepare replaced session %s with %s", before.ID, after.ID)
			}
		})
	}
}
