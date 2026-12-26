package resolver

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type usenetQualityIndexer struct {
	*fakeIndexer
	failTorrent bool
}

func (i usenetQualityIndexer) FetchNZB(ctx context.Context, release core.Release) ([]byte, error) {
	if i.failTorrent && release.Protocol == core.ProtocolTorrent {
		return nil, errors.New("cached source could not be opened")
	}
	return i.fakeIndexer.FetchNZB(ctx, release)
}

func TestUsenetFirstBelowProfileMinimum(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		height                               int
		always, estimated                    bool
		noAlternative, preferLow             bool
		pinned, excludeUpgrade               bool
		betterUsenet, lowUpgrade             bool
		fresh, autoSlot, incompatible, mixed bool
		failTorrent, skipFallback            bool
		exactAuto                            bool
		want                                 string
	}{
		{name: "unprobed cached 4K beats measured 320p on replay", height: 320, want: "torrent"},
		{name: "unprobed cached 4K beats measured 320p on first play", height: 320, fresh: true, want: "torrent"},
		{name: "Auto slot considers unprobed cached 4K", height: 320, autoSlot: true, want: "torrent"},
		{name: "preferred Auto slot considers unprobed cached 4K", height: 320, autoSlot: true, exactAuto: true, want: "torrent"},
		{name: "Auto slot retains its Usenet fallback", height: 320, noAlternative: true, autoSlot: true, want: "usenet"},
		{name: "normal ranking uses measured height", height: 320, fresh: true, mixed: true, want: "torrent"},
		{name: "device cannot decode alternative", height: 320, incompatible: true, want: "usenet"},
		{name: "no replacement keeps prepared source", height: 320, noAlternative: true, want: "usenet"},
		{name: "Always Usenet keeps prepared source", height: 320, always: true, skipFallback: true, want: "usenet"},
		{name: "a source at the minimum keeps priority", height: 1080, skipFallback: true, want: "usenet"},
		{name: "estimated height keeps priority", height: 320, estimated: true, skipFallback: true, want: "usenet"},
		{name: "unknown height keeps priority", skipFallback: true, want: "usenet"},
		{name: "explicit version keeps priority", height: 320, preferLow: true, want: "usenet"},
		{name: "owner pin keeps priority", height: 320, pinned: true, want: "usenet"},
		{name: "excluded alternate keeps prepared source", height: 320, excludeUpgrade: true, want: "usenet"},
		{name: "another qualifying Usenet source wins first", height: 320, betterUsenet: true, want: "better-usenet"},
		{name: "alternate below minimum keeps prepared source", height: 320, lowUpgrade: true, want: "usenet"},
		{name: "failed alternative keeps Usenet and availability", height: 320, failTorrent: true, want: "usenet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := matrixTitle()
			cfg := testCfg()
			cfg.Resolver.SourcePreference = PreferUsenet
			cfg.Resolver.SourceAlwaysFirst = tc.always
			if tc.mixed {
				cfg.Resolver.SourcePreference = ""
			}
			releases := routingReleases("The.Signal.1999.2160p.WEB-DL.DDP5.1.H.264-OTHER")
			releases[0].Name = "The.Signal.1999.AAC.MP4-Mobile"
			if tc.lowUpgrade {
				releases[1].Name = "The.Signal.1999.480p.WEB-DL.H.264-OTHER"
			}
			if tc.incompatible {
				releases[1].Name = "The.Signal.1999.2160p.WEB-DL.HEVC-OTHER"
			}
			if tc.mixed {
				releases[0].Name = "The.Signal.1999.2160p.WEB-DL.AAC.H.264-Mobile"
			}
			prepared := withParsed(releases[0])
			if tc.noAlternative {
				releases = releases[:1]
			}
			if tc.betterUsenet {
				releases = append(releases, rel("better-usenet", "The.Signal.1999.2160p.WEB-DL.DDP5.1.H.264-GRP", 8000))
			}
			indexer := usenetQualityIndexer{fakeIndexer: &fakeIndexer{releases: releases}, failTorrent: tc.failTorrent}
			s := New(indexer, fakeHealth{}, nil, cfg, Options{
				ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
					if r.ID != prepared.ID {
						return core.MediaInfo{}, false
					}
					video := core.StreamInfo{Type: "video", Codec: "h264", Width: tc.height * 16 / 9, Height: tc.height}
					return core.MediaInfo{Container: "mp4", Streams: []core.StreamInfo{
						video, {Type: "audio", Codec: "aac", Language: "en"},
					}, Estimated: r.ID == prepared.ID && tc.estimated}, true
				},
			})
			defer s.Close()
			s.SetSourceSignals(cachedSet{hashA: true})
			s.rememberSearchResults(searchRequestFor(title), releases)
			if tc.pinned {
				preferRelease(t, s, prepared.ID, false)
			}
			req := core.ResolveRequest{Title: title, Client: appleTVCaps()}
			if tc.excludeUpgrade {
				req.Exclude = []string{"torrent"}
			}
			if tc.incompatible {
				req.Client.VideoCodecs = []string{"h264"}
				req.Client.NoVideoTranscode = true
			}
			if tc.autoSlot {
				req.Prefer = core.KindAutoVersionID
				req.PreferredOnly = tc.exactAuto
			}
			if tc.preferLow {
				req.Prefer = prepared.ID
				req.PreferredOnly = true
			}
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			resolve := func() (*core.Resolution, error) {
				if tc.fresh {
					return s.Resolve(ctx, req)
				}
				return s.RecheckPreparedAuto(ctx, req, &core.Resolution{
					Title: title.Key, Release: prepared, NZB: []byte("nzb:usenet"), HealthVerified: true,
				})
			}
			got, err := resolve()
			if err != nil || got == nil {
				t.Fatalf("resolve: result=%+v err=%v", got, err)
			}
			if got.Release.ID != tc.want {
				t.Fatalf("selected %q, want %q", got.Release.ID, tc.want)
			}
			if tc.autoSlot && got.VersionSelector != core.KindAutoVersionID {
				t.Fatalf("selected version %q, want Auto slot", got.VersionSelector)
			}
			traces := s.Traces()
			if len(traces) == 0 || traces[0].Winner != tc.want {
				t.Fatalf("trace did not report selected release %q", tc.want)
			}
			if tc.skipFallback && slices.ContainsFunc(traces[0].Candidates, func(candidate CandidateTrace) bool {
				return candidate.ReleaseID == "torrent"
			}) {
				t.Fatal("considered another source when the Usenet pass should have ended the resolve")
			}
			if tc.mixed && !slices.ContainsFunc(traces[0].Candidates, func(candidate CandidateTrace) bool {
				return candidate.ReleaseID == prepared.ID && candidate.Height == core.ResolutionTier(568, 320)
			}) {
				t.Fatal("normal ranking did not use the measured resolution")
			}
			if tc.failTorrent {
				if !slices.ContainsFunc(traces[0].Candidates, func(candidate CandidateTrace) bool {
					return candidate.ReleaseID == "torrent" && candidate.Attempted && candidate.Rejected
				}) {
					t.Fatal("expected the 4K alternative to be tried and rejected")
				}
				if available, known := s.Available(t.Context(), title.Key); !known || !available {
					t.Fatal("a failed upgrade marked the playable title unavailable")
				}
			}
		})
	}
}

func TestUsenetQualityComparisonUsesExistingDeadline(t *testing.T) {
	profile := core.QualityProfile{MinHeight: 720}
	res := &core.Resolution{Release: core.Release{Protocol: core.ProtocolUsenet, Info: core.ReleaseInfo{Height: 320}}}
	route := &usenetRouting{discoveryDeadline: time.Now().Add(-time.Second)}
	if route.canCompareQuality(t.Context(), res, profile) {
		t.Fatal("started a quality comparison after the original deadline")
	}
}
