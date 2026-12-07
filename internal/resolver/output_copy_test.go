package resolver

import (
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
