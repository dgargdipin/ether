package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAutoCachePreferenceKeepsOwnerAndDeviceRules(t *testing.T) {
	s := &Service{}
	now := time.Unix(500, 0)
	s.SetLocalCacheStates(func(_ context.Context, _ []string) map[string]core.ReleaseCacheState {
		return map[string]core.ReleaseCacheState{
			"base": {Bytes: 50, Size: 100, LastPlayed: now},
			"disk": {Bytes: 100, Size: 100},
		}
	})
	ctx := context.WithValue(t.Context(), cacheAutoKey{}, true)
	base := candidate{
		rel:             core.Release{ID: "base", Protocol: core.ProtocolUsenet, Score: 10},
		keys:            rankKeys{height: 1080, position: 1},
		langOK:          true,
		trackPreference: 2,
		audioEvidence:   core.AudioConfirmed,
	}
	for _, tc := range []struct {
		name   string
		edit   func(*candidate)
		prefer string
		want   string
	}{
		{name: "cache breaks a tie", want: "disk"},
		{name: "owner track", edit: func(c *candidate) { c.trackPreference = 0 }, want: "base"},
		{name: "assumed audio", edit: func(c *candidate) { c.audioEvidence-- }, want: "base"},
		{name: "fallback", edit: func(c *candidate) { c.policy.Fallback++ }, want: "base"},
		{name: "score", edit: func(c *candidate) { c.rel.Score-- }, want: "disk"},
		{name: "height", edit: func(c *candidate) { c.keys.height = 720 }, want: "base"},
		{name: "device", edit: func(c *candidate) { c.videoPenalty++ }, want: "base"},
		{name: "edition", edit: func(c *candidate) { c.rel.Info.Edition = "extended" }, want: "base"},
		{name: "source", edit: func(c *candidate) { c.rel.Protocol = core.ProtocolTorrent }, want: "base"},
		{name: "pack", edit: func(c *candidate) { c.keys.pack = true }, want: "base"},
		{name: "explicit selection", prefer: "base", want: "base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disk := base
			disk.rel.ID = "disk"
			if tc.edit != nil {
				tc.edit(&disk)
			}
			cands := []candidate{base, disk}
			s.preferCachedUsenetPeers(ctx, core.ResolveRequest{Prefer: tc.prefer}, cands)
			if cands[0].rel.ID != tc.want {
				t.Fatalf("winner = %s, want %s", cands[0].rel.ID, tc.want)
			}
			if tc.want == "disk" && (cands[0].cacheTier != 2 || cands[1].cacheTier != 1) {
				t.Fatalf("complete and partial tiers = %d, %d", cands[0].cacheTier, cands[1].cacheTier)
			}
		})
	}
}

func TestResolveAutoChoosesEquivalentCachedCopy(t *testing.T) {
	a := rel("recent", "The.Signal.1999.1080p.WEB-DL.H264.AAC-GRPA", 4000)
	b := rel("disk", "The.Signal.1999.1080p.WEB-DL.H264.AAC-GRPB", 4000)
	b.PubDate = a.PubDate.Add(-24 * time.Hour)
	a.Protocol, b.Protocol = core.ProtocolUsenet, core.ProtocolUsenet
	indexer := &fakeIndexer{releases: []core.Release{a, b}}
	s := New(indexer, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	s.SetLocalCacheStates(func(_ context.Context, _ []string) map[string]core.ReleaseCacheState {
		return map[string]core.ReleaseCacheState{b.ID: {Bytes: b.Size, Size: b.Size}}
	})
	res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if err != nil {
		t.Fatal(err)
	}
	if res.Release.ID != b.ID || res.CacheTier != 2 {
		t.Fatalf("winner = %s, cache tier = %d", res.Release.ID, res.CacheTier)
	}
}
