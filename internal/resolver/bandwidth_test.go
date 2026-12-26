package resolver

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestClientBitrateFitBeatsVerifiedLargeSource(t *testing.T) {
	for _, remote := range []bool{false, true} {
		big := rel("big", "The.Signal.1999.1080p.WEB-DL.H.264-GRP", 8000)
		small := rel("small", "The.Signal.1999.1080p.WEB-DL.H.264-GRP", 1200)
		svc := New(&fakeIndexer{releases: []core.Release{big, small}}, fakeHealth{}, nil, testCfg(), Options{})
		svc.markVerified(context.Background(), big.ID)
		caps := webCaps()
		caps.Remote = remote
		caps.MaxBitrateKbps = 2000
		res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: caps})
		if err != nil || res.Release.ID != "small" {
			t.Fatalf("remote=%v selected oversized verified source: %v %v", remote, res, err)
		}
	}
}

func TestRequestedSourceSizeBeatsBitrateFit(t *testing.T) {
	oversize := core.Release{ID: "oversize", Info: core.ReleaseInfo{Height: 1080}}
	fitting := core.Release{ID: "fitting", Info: core.ReleaseInfo{Height: 720}}
	// Its label says 720p, but the probed picture is too wide for the preset.
	wide := core.Release{ID: "wide", Info: core.ReleaseInfo{Height: 720}}
	probe := core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Width: 1440, Height: 700}}}
	cands := []candidate{
		{rel: oversize, sizeFit: sourceSizeFit(oversize, core.MediaInfo{}, 1280, 720), bandwidth: 1, langOK: true},
		{rel: wide, sizeFit: sourceSizeFit(wide, probe, 1280, 720), bandwidth: 1, langOK: true},
		{rel: fitting, sizeFit: sourceSizeFit(fitting, core.MediaInfo{}, 1280, 720), bandwidth: -1, langOK: true, fallback: true},
	}
	favorSourceSize(cands)
	if cands[0].rel.ID != fitting.ID || cands[1].rel.ID != oversize.ID || cands[2].rel.ID != wide.ID {
		t.Fatalf("unexpected size ranking: %s, %s, %s", cands[0].rel.ID, cands[1].rel.ID, cands[2].rel.ID)
	}
}
