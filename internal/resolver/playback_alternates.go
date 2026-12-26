package resolver

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// PlaybackAlternates ranks candidates already known for this title. A warm
// or remembered source can have no alternates attached to its resolution.
func (s *Service) PlaybackAlternates(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, primary *core.Resolution) []core.Release {
	return s.playbackAlternates(ctx, req, profile, primary, false)
}

// BetterPreparedReleases rechecks Auto's prepared winner against known
// candidates for this play. It does not discover or validate new releases.
func (s *Service) BetterPreparedReleases(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, primary *core.Resolution, probe core.MediaInfo) []core.Release {
	if !probe.Estimated && probe.Video() != nil {
		ctx = context.WithValue(ctx, preparedVideoKey{}, preparedVideo{releaseID: primary.Release.ID, info: probe})
	}
	return s.playbackAlternates(ctx, req, profile, primary, true)
}

type preparedVideoKey struct{}

type preparedVideo struct {
	releaseID string
	info      core.MediaInfo
}

func (s *Service) playbackAlternates(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, primary *core.Resolution, betterOnly bool) []core.Release {
	const maxPool = 128
	req = s.withClientDeliveryBudget(req)
	search := s.cachedSearchRequest(req.Title)
	key := searchCacheKey(search)
	cached, _ := s.peekSearchCache(key)
	preferredHeight := req.Client.PreferredSourceHeight
	var library []core.Release
	if !betterOnly || preferredHeight >= 720 {
		libraryReq := req
		libraryReq.Exclude = nil
		libraryReq.SetAsideSlow = nil
		library, _, _, _ = s.libraryCandidates(ctx, libraryReq, search, profile, "", nil, true)
		viewerCtx := ctx
		if req.User != nil {
			viewerCtx = core.WithCatalogViewer(ctx, req.User)
		}
		library = append(library, s.localFilesFor(viewerCtx, search)...)
	}

	results := [][]core.Release{primary.Alternates, library, cached}
	if betterOnly && preferredHeight >= 720 {
		results = append(results, s.peekLiveSearch(key))
	}
	pool := []core.Release{primary.Release}
	seen := map[string]bool{primary.Release.ID: true}
	add := func(include func(core.Release) bool) {
		for _, releases := range results {
			for _, r := range releases {
				if ctx.Err() != nil || len(pool) >= maxPool {
					return
				}
				if r.ID == "" || seen[r.ID] || slices.Contains(req.Exclude, r.ID) || slices.Contains(req.SetAsideSlow, r.ID) ||
					!core.SameReleaseCut(r.Info, primary.Release.Info) ||
					(include != nil && !include(r)) {
					continue
				}
				seen[r.ID] = true
				pool = append(pool, r)
			}
		}
	}
	if betterOnly && preferredHeight >= 720 {
		hd := func(r core.Release) bool { return r.Info.Height >= 720 && r.Info.Height <= preferredHeight }
		if len(req.Client.VideoCodecs) > 0 {
			// A large queue of HD encodes must not fill the pool before
			// we see the releases that could copy video on this device.
			var releases []core.Release
			for _, list := range results {
				for _, rel := range list {
					if hd(rel) {
						releases = append(releases, rel)
					}
				}
			}
			probeCtx := s.withProbePage(ctx, releases)
			add(func(r core.Release) bool {
				if !hd(r) {
					return false
				}
				if info, ok := s.probedMediaIn(probeCtx, r); ok {
					if v := info.Video(); v != nil {
						return req.Client.SupportsVideo(v.Codec)
					}
				}
				return r.Info.VideoCodec != "" && req.Client.SupportsVideo(r.Info.VideoCodec)
			})
		}
		add(hd)
	}
	add(nil)
	cfg := s.resolverCfg()
	mode := cfg.PreferDirectVersions
	usenetFirst := strings.EqualFold(strings.TrimSpace(cfg.SourcePreference), PreferUsenet)
	rankCtx := core.WithLocalResponse(ctx)
	if betterOnly && mode == "only" {
		// Keep the encode-only cached winner as a comparison baseline.
		rankCtx = forVersionMenu(rankCtx)
	}
	ranked, _, err := s.rankCandidatesLocal(rankCtx, req, search, profile, pool, nil, "", false)
	if err != nil {
		return nil
	}

	if betterOnly {
		favorRequestedSource(ranked, req.Client)
	}
	baseline := candidate{langOK: true}
	var found bool
	for _, c := range ranked {
		if releaseparse.IsStereo(c.rel.Info.Stereo3D) && !preferredStereo(c, profile, req.Client) {
			continue
		}
		if c.rel.ID == primary.Release.ID {
			baseline, found = c, true
			break
		}
	}
	if betterOnly && !found {
		return nil
	}
	var alternates []candidate
	for _, c := range ranked {
		if releaseparse.IsStereo(c.rel.Info.Stereo3D) && !preferredStereo(c, profile, req.Client) {
			continue
		}
		if usenetFirst && c.rel.Protocol != core.ProtocolUsenet &&
			(cfg.SourceAlwaysFirst || primary.Release.Protocol == core.ProtocolUsenet) {
			continue
		}
		if c.rel.ID == primary.Release.ID {
			if betterOnly {
				break
			}
			continue
		}
		if betterOnly && !(c.preferredStereo && !baseline.preferredStereo) && c.trackPreference <= baseline.trackPreference && c.bandwidth <= baseline.bandwidth {
			caps := req.Client
			hd := c.rel.Info.Height >= 720 && c.rel.Info.Height <= 1080 && baseline.rel.Info.Height > 1080
			compact := hd && caps.MaxBitrateKbps > 0 && caps.MaxBitrateKbps <= 12000 && !caps.DefaultRemoteBitrate
			requestedHeight := c.rel.Info.Height >= 720 && c.rel.Info.Height <= preferredHeight && baseline.rel.Info.Height > preferredHeight
			if !requestedHeight && preferredHeight >= 720 && c.rel.Info.Height >= 720 && c.rel.Info.Height <= preferredHeight {
				requestedHeight = c.knownVideoCopy() && baseline.videoPenalty > 0
			}
			// An audio-only improvement is worth switching a usable
			// source when the alternative already has health evidence.
			betterVideo := c.videoPenalty < baseline.videoPenalty
			if preferredHeight >= 720 && c.videoPenalty == 0 {
				betterVideo = c.knownVideoCopy() && baseline.videoPenalty > 0
			}
			betterFit := betterVideo || c.verified && c.audio == audioCopies && baseline.audio == audioConverts
			if !compact && !requestedHeight && (mode == "off" || !betterFit) {
				continue
			}
		}
		if (c.fallback && !betterOnly) || c.belowScore || c.identityWeak && !baseline.identityWeak ||
			c.policy.Fallback > baseline.policy.Fallback || !c.langOK && baseline.langOK || c.trackPreference < baseline.trackPreference {
			continue
		}
		alternates = append(alternates, c)
	}
	// The prepared-source path consumes these without the resolver's
	// normal parallel validation. Promote a ready peer ahead of a cold
	// torrent without changing the preferred compatibility or policy tier.
	for i, c := range alternates {
		if protocolOf(c.rel) != core.ProtocolTorrent || c.verified || s.candidateKnownCached(c) {
			continue
		}
		next := slices.IndexFunc(alternates[i+1:], func(peer candidate) bool {
			ready := peer.localFirst || peer.verified || s.candidateKnownCached(peer) ||
				(protocolOf(peer.rel) == core.ProtocolUsenet && vault.KeyOf(peer.rel) != "")
			return ready && sameQuality(c, peer) && peer.bandwidth >= c.bandwidth &&
				peer.trackPreference == c.trackPreference && peer.audioUnverified == c.audioUnverified &&
				peer.identityWeak == c.identityWeak && peer.identityConflict == c.identityConflict
		})
		if next >= 0 {
			j := i + 1 + next
			ready := alternates[j]
			copy(alternates[i+1:j+1], alternates[i:j])
			alternates[i] = ready
		}
	}
	out := make([]core.Release, 0, len(alternates))
	for _, c := range alternates {
		out = append(out, c.rel)
	}
	return out
}

type preparedAutoKey struct{}

func preparedAutoSource(ctx context.Context) *core.Resolution {
	res, _ := ctx.Value(preparedAutoKey{}).(*core.Resolution)
	return res
}

// RecheckPreparedAuto puts the prepared source back into ordinary playback
// ranking alongside current search results. Expired searches can discover
// newly posted releases even when playback already has a usable payload.
func (s *Service) RecheckPreparedAuto(ctx context.Context, req core.ResolveRequest, primary *core.Resolution) (*core.Resolution, error) {
	return s.Resolve(context.WithValue(ctx, preparedAutoKey{}, primary), req)
}

type playProbeRecheckKey struct{}

// RecheckPlayProbeAuto keeps delivery-time ranking and source admission,
// using the probe's candidates and the cache for discovery.
func (s *Service) RecheckPlayProbeAuto(ctx context.Context, req core.ResolveRequest, primary *core.Resolution) (*core.Resolution, error) {
	return s.RecheckPreparedAuto(context.WithValue(ctx, playProbeRecheckKey{}, true), req, primary)
}

// preparedHDRRefresh keeps lower-range replay sources from relying on a
// successful but incomplete-in-practice search for its full cache lifetime.
// Preserve the previous results as candidates if the refresh is incomplete.
func (s *Service) preparedHDRRefresh(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, prepared *core.Resolution) ([]core.Release, bool) {
	if prepared == nil || !playbackSearch(ctx) || core.CachedIndexerSearch(ctx) {
		return nil, false
	}
	want := 1
	if req.Client.DolbyVision && profile.AllowDolbyVision {
		want = 2
	}
	s.mu.RLock()
	cached, ok := s.searchCache[searchCacheKey(search)]
	s.mu.RUnlock()
	if !ok || !cached.serves(search) || !s.now().Before(cached.expires) || s.now().Sub(cached.refreshed) < freshReleaseCooloff {
		return nil, false
	}
	probe, probed := s.probedMediaIn(ctx, prepared.Release)
	caps, _ := devicePlaybackCaps(req.Client, 0, false)
	hybrid := hasHybridDolbyVision(prepared.Release.Name, probe, probed)
	if deviceRangeFit(prepared.Release, req.Title, caps, probe, probed, profile, hybrid) >= want {
		return nil, false
	}
	core.NotePrivateHashes(ctx, cached.private)
	return cached.results, true
}
