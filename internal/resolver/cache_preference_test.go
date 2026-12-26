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
		{name: "unknown audio", edit: func(c *candidate) { c.audioEvidence = core.AudioUnknown }, want: "disk"},
		{name: "mismatched audio", edit: func(c *candidate) { c.audioEvidence = core.AudioProbeMismatch }, want: "base"},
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
			s.preferCachedUsenetPeers(ctx, core.ResolveRequest{Prefer: tc.prefer}, cands, nil)
			if cands[0].rel.ID != tc.want {
				t.Fatalf("winner = %s, want %s", cands[0].rel.ID, tc.want)
			}
			if tc.want == "disk" && (cands[0].cacheTier != 2 || cands[1].cacheTier != 1) {
				t.Fatalf("complete and partial tiers = %d, %d", cands[0].cacheTier, cands[1].cacheTier)
			}
		})
	}
}

func TestActiveCachedPeerUsesCompatibleEvidenceWithoutSharedIndex(t *testing.T) {
	s := &Service{}
	s.SetLocalCacheStates(func(context.Context, []string) map[string]core.ReleaseCacheState {
		return nil
	})
	s.SetActiveCachedReleases(func([]string) map[string]bool {
		return map[string]bool{"active": true}
	})
	ctx := context.WithValue(t.Context(), cacheAutoKey{}, &autoCacheStates{})
	listing := candidate{
		rel:    core.Release{ID: "listing", Protocol: core.ProtocolUsenet},
		keys:   rankKeys{height: 1080},
		langOK: true,
	}
	for _, tc := range []struct {
		name  string
		edit  func(*candidate, *candidate)
		block string
	}{
		{name: "probed subtitles and unprobed peer"},
		{name: "both probed", edit: func(a, b *candidate) { b.subtitlesProbed = true }, block: "subtitles"},
		{name: "both listings", edit: func(a, b *candidate) { a.subtitlesProbed = false }, block: "subtitles"},
		{name: "known missing subtitles", edit: func(a, b *candidate) {
			a.hasViewerSubtitles, a.subtitlesMissing, b.hasViewerSubtitles = false, true, true
		}, block: "subtitles"},
		{name: "known wrong audio", edit: func(a, _ *candidate) { a.audioEvidence = core.AudioProbeMismatch }, block: "audioLanguage"},
		{name: "unverified required audio", edit: func(a, _ *candidate) { a.audioUnverified = true }, block: "audioLanguage"},
		{name: "below score", edit: func(a, _ *candidate) { a.belowScore = true }, block: "score"},
		{name: "below quality", edit: func(a, _ *candidate) { a.fallback = true }, block: "quality"},
		{name: "policy fallback", edit: func(a, _ *candidate) { a.policy.Fallback = 1 }, block: "profile"},
		{name: "device preference", edit: func(a, _ *candidate) { a.videoPenalty = 1 }, block: "device"},
		{name: "edition", edit: func(a, _ *candidate) { a.rel.Info.Edition = "extended" }, block: "edition"},
		{name: "height", edit: func(a, _ *candidate) { a.keys.height = 720 }, block: "height"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, active := listing, listing
			active.rel.ID, active.trace = "active", 1
			active.audioEvidence = core.AudioConfirmed
			active.subtitlesProbed, active.hasViewerSubtitles = true, true
			if tc.edit != nil {
				tc.edit(&active, &peer)
			}
			ranked := []candidate{peer, active}
			trace := &Trace{Candidates: []CandidateTrace{{ReleaseID: peer.rel.ID}, {ReleaseID: active.rel.ID}}}
			s.preferCachedUsenetPeers(ctx, core.ResolveRequest{}, ranked, trace)
			got := trace.Candidates[1]
			if tc.block == "" {
				if ranked[0].rel.ID != active.rel.ID || !got.CachePromoted || !cachedUsenetPrecedes(ranked[0], ranked[1]) {
					t.Fatalf("active release was not promoted: winner=%s trace=%+v", ranked[0].rel.ID, got)
				}
			} else if ranked[0].rel.ID != peer.rel.ID || got.CachePromoted || got.CacheBlock != tc.block {
				t.Fatalf("want block %q: winner=%s trace=%+v", tc.block, ranked[0].rel.ID, got)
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
