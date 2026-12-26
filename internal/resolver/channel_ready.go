package resolver

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

const channelReadyTTL = 5 * time.Minute

// ReadyChannelRelease reads existing discovery and verification evidence only.
// It never searches, probes a source, or queues an uncached download.
func (s *Service) ReadyChannelRelease(ctx context.Context, req core.ResolveRequest) (core.Release, bool) {
	if req.Title == nil || req.Client.BroadcastBitrateKbps <= 0 {
		return core.Release{}, false
	}
	sreq := s.titleSearchRequest(req.Title)
	results, _ := s.peekSearchCache(searchCacheKey(sreq))
	if req.Prefer != "" && !core.IsAutoVersionSelector(req.Prefer) {
		if r, ok := s.LookupRelease(req.Prefer); ok {
			results = withRelease(results, r)
		} else if p, ok := s.PinFor(req.Title.Key); ok && p.Release.ID == req.Prefer {
			results = withRelease(results, p.Release)
		} else if req.User != nil && req.User.ID > 0 {
			if vc, ok := s.ViewerChoiceFor(req.User.ID, req.Title.Key); ok && vc.Scope == "title" && vc.Release.ID == req.Prefer {
				results = withRelease(results, vc.Release)
			}
		}
	} else {
		if pin, _ := s.pinForResolve(req); pin != nil {
			results = withRelease(results, pin.Release)
		}
		if vc := s.viewerTitleChoiceForResolve(ctx, req, channelExcludeSet(req.Exclude, req.SetAsideSlow)); vc != nil {
			results = withRelease(results, vc.Release)
		}
	}
	if req.Client.ChannelPreloadMaxHeight() == 2160 {
		// The shared discovery cache does not contain viewer-scoped file
		// inventory. Re-read that inventory also when opening an exact ID.
		results = s.stripNativeLocalFiles(results)
		for _, r := range s.nativeLocalFilesFor(ctx, req) {
			results = withRelease(results, r)
		}
	}
	return s.readyChannelFrom(ctx, req, results)
}

// ReadyRememberedChannelRelease validates a recently played source supplied by
// playback after a cold restart; it does not turn a stored title into evidence.
func (s *Service) ReadyRememberedChannelRelease(ctx context.Context, req core.ResolveRequest, r core.Release) (core.Release, bool) {
	got, ok := s.readyChannelFromMode(ctx, req, withRelease(nil, r), false)
	if ok {
		s.rememberReleases(req.Title, []core.Release{got})
	}
	return got, ok
}

func channelExcludeSet(lists ...[]string) map[string]bool {
	total := 0
	for _, ids := range lists {
		total += len(ids)
	}
	if total == 0 {
		return nil
	}
	out := make(map[string]bool, total)
	for _, ids := range lists {
		for _, id := range ids {
			out[id] = true
		}
	}
	return out
}

func (s *Service) readyChannelFrom(ctx context.Context, req core.ResolveRequest, results []core.Release) (core.Release, bool) {
	return s.readyChannelFromMode(ctx, req, results, true)
}

func (s *Service) readyChannelFromMode(ctx context.Context, req core.ResolveRequest, results []core.Release, allowFallback bool) (core.Release, bool) {
	if req.Title == nil || req.Client.BroadcastBitrateKbps <= 0 {
		return core.Release{}, false
	}
	cfg := s.resolverCfg()
	sreq := s.cachedSearchRequest(req.Title)
	var route *usenetRouting
	if usenetFirstConfigured(cfg) && (cfg.SourceAlwaysFirst || core.IsAutoVersionSelector(req.Prefer)) {
		route = &usenetRouting{only: cfg.SourceAlwaysFirst, preferLocal: core.IsAutoVersionSelector(req.Prefer)}
		results = expandReleaseFallbacks(results)
	}
	exclude := channelExcludeSet(req.Exclude, req.SetAsideSlow)
	explicitPrefer := req.Prefer != "" && !core.IsAutoVersionSelector(req.Prefer)
	profile := SelectProfileForTitle(s.qualityCfg(), req.Client, req.User, req.Title, s.membershipFor(ctx, req.Title))
	uhdOpening := req.Client.ChannelPreloadMaxHeight() == 2160

	publication := releasepolicy.MoviePublicationFor(req.Title, s.now())
	eligible := func(r core.Release, requireVerified bool) bool {
		if explicitPrefer && r.ID != req.Prefer || exclude[r.ID] || excludedByRelease(req.ExcludeReleases, r) ||
			r.Size <= 0 || r.Info.FullSeason || s.isBadRelease(r) || s.recentlyFailedRelease(r) ||
			!s.ChannelSourceAllowed(ctx, r, req.Client, req.Title) || publication.Reject(r) != "" {
			return false
		}
		if uhdOpening && (max(r.Info.Height, releaseparse.Parse(r.Name).Height) < 2160 ||
			(usenetOnlyConfigured(cfg) && r.Protocol != core.ProtocolUsenet)) {
			return false
		}
		if uhdOpening && (r.GrantedLocalFile() || s.knownCached(r)) {
			// Opening still applies the normal provider health check and
			// validates the actual streams before handing them to playout.
			return true
		}
		if requireVerified {
			at, ok := s.verifiedAtRelease(ctx, r)
			if !ok || s.now().Before(at) || s.now().Sub(at) > channelReadyTTL {
				return false
			}
		}
		if r.Protocol == core.ProtocolTorrent && !s.knownCached(r) && len(r.DebridCached) == 0 {
			return false
		}
		return true
	}

	// Owner pins lead Auto. A strict pin never falls back to another source;
	// a preferred pin falls through if unavailable.
	if pin, _ := s.pinForResolve(req); pin != nil && route.allowsExplicit(pin.Release) {
		if idx := slices.IndexFunc(results, func(r core.Release) bool { return r.ID == pin.Release.ID }); idx >= 0 && eligible(results[idx], true) {
			return results[idx], true
		}
		if !pin.Fallback {
			return core.Release{}, false
		}
		if exclude == nil {
			exclude = map[string]bool{}
		}
		exclude[pin.Release.ID] = true
	}

	if !explicitPrefer {
		local := slices.DeleteFunc(slices.Clone(results), func(r core.Release) bool {
			return !r.GrantedLocalFile() || !eligible(r, true)
		})
		if ranked, _, err := s.rankCandidatesLocal(ctx, req, sreq, profile, local, nil, "", false); err == nil {
			for _, c := range ranked {
				if c.localFirst {
					return c.rel, true
				}
			}
		}
	}

	// Saved viewer version choices lead ordinary ranking when ready.
	if vc := s.viewerTitleChoiceForResolve(ctx, req, exclude); vc != nil && route.allowsExplicit(vc.Release) {
		if idx := slices.IndexFunc(results, func(r core.Release) bool { return r.ID == vc.Release.ID }); idx >= 0 && eligible(results[idx], true) &&
			s.rememberedChoiceRejectReason(results[idx], s.withBroadcastEpisodes(ctx, sreq, results[idx:idx+1]), exclude) == "" {
			vReq := req
			vReq.Prefer, vReq.PreferredOnly = results[idx].ID, true
			rankProfile := profile
			if cfg.OfferHigherVersions {
				if relaxed, ok := relaxedVariantProfile(profile, req.Client); ok {
					rankProfile = relaxed
				}
			}
			if ranked, _, err := s.rankCandidatesLocal(ctx, vReq, sreq, rankProfile, []core.Release{results[idx]}, nil, "", false); err == nil && len(ranked) > 0 {
				return ranked[0].rel, true
			}
		}
	}

	pick := func(pass *usenetRouting, requireVerified bool) (core.Release, bool) {
		pool := make([]core.Release, 0, 8)
		for _, r := range results {
			if len(pool) >= 32 {
				break
			}
			if !pass.allows(r) || !eligible(r, requireVerified) {
				continue
			}
			pool = append(pool, r)
		}
		if len(pool) == 0 {
			return core.Release{}, false
		}
		ranked, _, err := s.rankCandidatesLocal(ctx, req, sreq, profile, pool, nil, "", false)
		if err != nil || len(ranked) == 0 {
			return core.Release{}, false
		}
		return ranked[0].rel, true
	}

	if got, ok := pick(route, true); ok {
		return got, true
	}
	if route == nil || route.only || !allowFallback {
		return core.Release{}, false
	}
	// Do not fall back to a non-Usenet source while a viable Pass 1 candidate
	// sits unverified in the search cache; let normal Resolve try it first.
	if _, pending := pick(route, false); pending {
		return core.Release{}, false
	}
	fallback := &usenetRouting{fallback: true, preferLocal: true}
	return pick(fallback, true)
}

// ResolveReadyChannel opens a ready candidate selected by the channel race.
// An ordinary Auto tune first checks for a preferred local file.
func (s *Service) ResolveReadyChannel(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	exactUHD := req.Client.OpensReadyUHDChannelSource()
	if exactUHD {
		req.Prefer = req.Client.BroadcastReadyRelease
	} else {
		pin, pinNote := s.pinForResolve(req)
		if pinNote == pinSkippedByRoutingNote {
			s.notePinSkippedByRouting(context.WithValue(ctx, requestBookkeepingKey{}, true), req, pinNote)
		}
		if req.Title != nil && core.IsAutoVersionSelector(req.Prefer) && pin == nil {
			search := s.searchRequest(ctx, req.Title)
			if s.mayHaveLocalFileFor(ctx, search) {
				profile := SelectProfileForTitle(s.qualityCfg(), req.Client, req.User, req.Title, s.membershipFor(ctx, req.Title))
				ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
				trace := Trace{}
				if res, _, _ := s.resolveLocalFileFirst(ctx, req, search, profile, s.localFilesFor(ctx, search), &trace); res != nil {
					return res, nil
				}
			}
			req.Prefer = req.Client.BroadcastReadyRelease
		}
	}
	r, ok := s.ReadyChannelRelease(ctx, req)
	if !ok || (exactUHD && r.ID != req.Prefer) {
		return nil, core.ErrNotAvailable
	}
	payload, err := s.fetchPlaybackCandidate(core.WithoutOnDemandStreams(ctx), r)
	if err != nil {
		return nil, err
	}
	r, _ = s.learnReleaseContent(ctx, req.Title.Key, r, payload)
	return &core.Resolution{Title: req.Title.Key, Release: r, NZB: payload, ResolvedAt: s.now()}, nil
}
