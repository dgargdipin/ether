package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/sessions"
)

func TestVelaResumeKeepsRememberedHDR10WithSDRViewport(t *testing.T) {
	for _, tc := range []struct {
		name         string
		remembered   bool
		unavailable  bool
		originalOnly bool
	}{
		{name: "remembered 4K HDR10", remembered: true},
		{name: "remembered 4K HDR10 original with conversion disabled", remembered: true, originalOnly: true},
		{name: "unavailable remembered release falls back to Auto", remembered: true, unavailable: true},
		{name: "Auto without a remembered release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			hdr := mkv("HDR", 5<<30, 90*time.Minute)
			hdr.Codec, hdr.Height, hdr.HDR = "hevc", 2160, true
			sdr := mkv("SDR", 3<<30, hdr.Duration)
			hdr.AudioLanguages, sdr.AudioLanguages = []string{"en"}, []string{"en"}
			if tc.unavailable {
				hdr.OpenErr = core.ErrSourceUnavailable
			}

			var transcoder realDecideTranscoder
			h := newHarness(t, []*fakeRelease{hdr, sdr}, nil, withPlaybackAndResolverDB, func(h *harness, _ *Options) {
				transcoder = realDecideTranscoder{fakeTranscoder: h.tr}
				h.testTranscode = transcoder
				h.cfg.Resolver.PreferDirectVersions = "only"
			})
			hdrName := "The.Signal.1999.ENGLISH.2160p.WEB-DL.HDR10.HEVC.DDP5.1-GRP"
			sdrName := "The.Signal.1999.ENGLISH.1080p.WEB-DL.H264.DDP5.1-GRP"
			releases := []core.Release{
				{ID: hdr.ID, Name: hdrName, Size: hdr.Size, Protocol: core.ProtocolUsenet, Info: releaseparse.Parse(hdrName)},
				{ID: sdr.ID, Name: sdrName, Size: sdr.Size, Protocol: core.ProtocolUsenet, Info: releaseparse.Parse(sdrName)},
			}
			indexer := reviewAudioIndexer{releases: &releases}
			service := resolver.New(indexer, reviewAudioHealth{}, h.m.resume.db, h.cfg, resolver.Options{Now: h.clock.Now})
			t.Cleanup(func() { _ = service.Close() })
			h.m.deps.Resolver = service
			h.m.deps.FetchNZB = indexer.FetchNZB
			active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
			events := sessions.NewEventBus(nil, active)
			t.Cleanup(events.Close)
			broker, err := sessions.NewBroker(sessions.BrokerDeps{
				Playback: h.m, Transcoder: transcoder, Progress: copySelectionProgress{}, Events: events,
				ActiveViewer: active,
				CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
				BitrateLimit: func(*core.Viewer) int { return 0 },
				OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
				Lookup: func(ctx context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
					return h.catalog.Get(ctx, key)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { broker.Close(ctx) })

			req := frontend.PlanRequest{
				Viewer: owner, Device: core.Device{ID: "sdr-screen"}, Protocol: "vela", Item: movieKey,
				Caps: core.ClientCaps{
					Protocol: "vela", ClientID: "sdr-screen", MaxHeight: 2160,
					Containers: []string{"mkv", "mp4"}, VideoCodecs: []string{"h264", "hevc"},
					AudioCodecs: []string{"aac", "eac3"},
				},
				Intent: frontend.PlayIntent{
					ViewerPlay: true, DeclaredCaps: true, Position: 8 * time.Minute,
					Options: core.DecideOptions{
						DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1,
						SDRViewportMaxWidth: 1920, SDRViewportMaxHeight: 1080,
					},
				},
			}
			if tc.originalOnly {
				allowTranscoding := false
				req.Intent.AllowTranscoding = &allowTranscoding
				req.Intent.OriginalPlayback = &core.OriginalPlaybackCapabilities{
					Version: 1, Range: true, DemuxContainers: []string{"mkv"},
					VideoDecoders: []string{"h264", "hevc"}, AudioDecoders: []string{"eac3"},
				}
				req.Caps.OriginalPlayback = req.Intent.OriginalPlayback
			}
			// Make both candidates known before Resume, as after opening Versions.
			if _, err := service.Resolve(ctx, core.ResolveRequest{Title: h.catalog.titles[movieKey], Client: req.Caps, User: owner}); err != nil {
				t.Fatal(err)
			}
			if tc.remembered {
				if err := service.RecordViewerChoice(ctx, owner.ID, h.catalog.titles[movieKey], hdr.ID, releases[0], nil); err != nil {
					t.Fatal(err)
				}
			}

			plan, err := broker.Plan(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if tc.originalOnly {
				if plan.ReleaseID != hdr.ID || plan.Decision.Kind != core.DecisionDirectPlay {
					t.Fatalf("Resume selected %q with %+v, want the remembered 4K original", plan.ReleaseID, plan.Decision)
				}
			} else if tc.remembered && !tc.unavailable {
				if plan.ReleaseID != hdr.ID || !plan.Decision.ToneMap || plan.Decision.MaxHeight != 2160 {
					t.Fatalf("Resume selected %q with %+v, want remembered HDR10 tone mapped at 2160p", plan.ReleaseID, plan.Decision)
				}
			} else if plan.ReleaseID != sdr.ID || plan.Decision.Kind != core.DecisionDirectPlay {
				t.Fatalf("Auto selected %q with %+v, want the 1080p SDR original", plan.ReleaseID, plan.Decision)
			}
		})
	}
}
