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
