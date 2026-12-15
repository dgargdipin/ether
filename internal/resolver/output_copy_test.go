package resolver

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAutoHLSRanksVideoCopyAtOutputCap(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.PreferDirectVersions = "only"
	cfg.Quality.DefaultAway = "4K"
	cfg.Transcode.RemoteMaxBitrateKbps = 8000
	remux := rel("remux", "The.Signal.1999.1080p.BluRay.REMUX.AVC-GRP", 20000)
	hd := rel("hd", "The.Signal.1999.1080p.WEB-DL.H264.AAC-GRP", 4000)
	svc := New(&fakeIndexer{releases: []core.Release{remux, hd}}, fakeHealth{}, nil, cfg, Options{})
	t.Cleanup(func() { _ = svc.Close() })
	req := core.ResolveRequest{Title: matrixTitle(), Client: core.ClientCaps{
		Platform: "Roku", Protocol: "plex", MaxHeight: 1080, PreferredSourceHeight: 1080,
		Remote: true, VideoCodecs: []string{"h264"},
	}}
	res, err := svc.Resolve(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Release.ID != hd.ID {
		t.Fatalf("Auto picked %s, want video copy %s", res.Release.ID, hd.ID)
	}
	req.Prefer, req.PreferredOnly = remux.ID, true
	res, err = svc.Resolve(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Release.ID != remux.ID {
		t.Fatalf("explicit choice picked %s, want %s", res.Release.ID, remux.ID)
	}
}

func TestAutoRankingUsesHDRDisplayCapability(t *testing.T) {
	for _, sink := range []struct {
		name string
		hdr  bool
		want string
	}{
		{name: "HDR10 and DV sink", hdr: true, want: "uhd"},
		{name: "SDR sink with the same HEVC decoder", want: "hd"},
	} {
		t.Run(sink.name, func(t *testing.T) {
			cfg := testCfg()
			cfg.Resolver.PreferDirectVersions = "only"
			cfg.Quality.Default = "4K"
			cfg.Quality.Profiles = []core.QualityProfile{{Name: "4K", MaxHeight: 2160, AllowHDR: true, AllowDolbyVision: true}}
			uhd := rel("uhd", "The.Signal.1999.2160p.UHD.BluRay.REMUX.DV.HDR10.HEVC-GRP", 40000)
			hd := rel("hd", "The.Signal.1999.1080p.BluRay.H264.AAC-GRP", 8000)
			svc := New(&fakeIndexer{releases: []core.Release{uhd, hd}}, fakeHealth{}, nil, cfg, Options{})
			t.Cleanup(func() { _ = svc.Close() })
			caps := core.ClientCaps{Protocol: "vela", MaxHeight: 2160, VideoCodecs: []string{"hevc", "h264"},
				Containers: []string{"mkv", "mp4"}, AudioCodecs: []string{"aac"}}
			if sink.hdr {
				caps.HDR10, caps.DolbyVision = true, true
				caps.HDRFormats, caps.DVProfiles, caps.DVProfileVariants = []string{"hdr10", "dv"}, []int{8}, []string{"8.1"}
			}
			req := core.ResolveRequest{Title: matrixTitle(), Client: caps}
			res, err := svc.Resolve(t.Context(), req)
			if err != nil || res.Release.ID != sink.want {
				t.Fatalf("Auto got %+v, %v, want %s", res, err, sink.want)
			}
		})
	}
}

func TestForegroundAutoVideoCopyPreference(t *testing.T) {
	dv := rel("dv", "The.Signal.1999.2160p.WEB-DL.DV.HEVC.AAC-GRP", 25000)
	uhd := rel("uhd", "The.Signal.1999.2160p.BluRay.REMUX.HEVC.DTS-GRP", 32000)
	hd := rel("hd", "The.Signal.1999.1080p.BluRay.H264.AAC-GRP", 8000)
	probed := func(r core.Release) (core.MediaInfo, bool) {
		video := core.StreamInfo{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8}
		audio := core.StreamInfo{Index: 1, Type: "audio", Codec: "aac", Channels: 2, Language: "en"}
		container := "mp4"
		switch r.ID {
		case dv.ID:
			video.Codec, video.Width, video.Height, video.BitDepth = "hevc", 3840, 2160, 10
			video.DolbyVision, video.DolbyVisionProfile = true, 5
		case uhd.ID:
			video.Codec, video.Width, video.Height = "hevc", 3840, 2160
			container, audio.Codec = "mkv", "dts"
		}
		return core.MediaInfo{Container: container, Streams: []core.StreamInfo{video, audio}}, true
	}

	for _, tc := range []struct {
		name, mode, prefer, failed, want, alternate string
		releases                                    []core.Release
		burn                                        bool
	}{
		{name: "only picks SDR copy over unsupported DV", mode: "only", releases: []core.Release{dv, hd}, want: hd.ID, alternate: dv.ID},
		{name: "strong keeps the higher ranked UHD", mode: "strong", releases: []core.Release{dv, hd}, want: dv.ID},
		{name: "off keeps the higher ranked UHD", mode: "off", releases: []core.Release{dv, hd}, want: dv.ID},
		{name: "only picks the better copy even with remux and audio conversion", mode: "only", releases: []core.Release{hd, uhd}, want: uhd.ID},
		{name: "only falls back to encoding when no video copies exist", mode: "only", releases: []core.Release{dv}, want: dv.ID},
		{name: "only tries the next copy when the best copy fails health", mode: "only", releases: []core.Release{dv, uhd, hd}, failed: uhd.ID, want: hd.ID},
		{name: "only tries conversion after the last copy fails health", mode: "only", releases: []core.Release{dv, hd}, failed: hd.ID, want: dv.ID},
		{name: "explicit UHD stays selected", mode: "only", releases: []core.Release{dv, hd}, prefer: dv.ID, want: dv.ID},
		{name: "required burn-in leaves quality order in place", mode: "only", releases: []core.Release{dv, hd}, burn: true, want: dv.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := matrixTitle()
			cfg := testCfg()
			cfg.Resolver.PreferDirectVersions = tc.mode
			cfg.Resolver.OptimisticStart = false
			health := fakeHealth{}
			if tc.failed != "" {
				health.unhealthy = map[string]bool{tc.failed: true}
			}
			svc := New(&fakeIndexer{releases: tc.releases}, health, nil, cfg, Options{ProbedMedia: probed})
			defer svc.Close()
			svc.rememberSearchResults(searchRequestFor(title), tc.releases)
			caps := appleTVCaps()
			caps.Protocol, caps.HDR10 = "plex", false
			caps.DVProfiles, caps.DVProfilesExplicit = []int{8}, true
			caps.VideoCodecs, caps.AudioCodecs, caps.Containers = []string{"h264", "hevc"}, []string{"aac"}, []string{"mp4"}
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			if tc.burn {
				ctx = core.WithSourceDecision(ctx, core.SourceDecision{Options: core.DecideOptions{
					DirectStream: true, AudioStream: -1, SubtitleStream: 2, BurnSubtitles: true,
				}})
			}
			res, err := svc.Resolve(ctx, core.ResolveRequest{
				Title: title, Client: caps, Prefer: tc.prefer, PreferredOnly: tc.prefer != "",
			})
			if err != nil || res == nil || res.Release.ID != tc.want {
				t.Fatalf("Resolve = %+v, %v; want %s", res, err, tc.want)
			}
			if tc.alternate != "" && !slices.ContainsFunc(res.Alternates, func(r core.Release) bool { return r.ID == tc.alternate }) {
				t.Fatalf("Resolve alternates = %+v; want %s available for open failover", res.Alternates, tc.alternate)
			}
		})
	}
}
