package resolver

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

type streamingVersionKey struct{}

func localVersionRelease(rel core.Release) bool {
	return isNativeLocalFile(rel) || rel.GrantedLocalFile()
}

// Drop local copies before ranking, including copies nested under a different
// release as fallbacks. Leave the shared search snapshot intact.
func streamingVersionReleases(results []core.Release) []core.Release {
	return slices.DeleteFunc(slices.Clone(expandReleaseFallbacks(results)), localVersionRelease)
}

// withMoreVersions augments both the list and detail projections. Local
// presence and release evidence are read by title. Opening this menu never
// fills the search cache or opens a media source.
func (s *Service) withMoreVersions(ctx context.Context, req core.ResolveRequest, versions []core.ReleaseVariant) []core.ReleaseVariant {
	if req.Title == nil || req.Client.Download || req.Client.BroadcastBitrateKbps > 0 {
		return versions
	}
	if req.Title.ManualType != "" && req.Title.ManualSearch == "" {
		return versions
	}
	kind := req.Title.Key.Kind()
	if kind != core.KindMovie && kind != core.KindEpisode {
		return versions
	}
	if len(versions) == 0 || !versions[0].Auto {
		return versions
	}
	auto := versions[0]
	if !localVersionRelease(auto.Release) {
		// A pin or in-progress source can intentionally lead Auto. Keep its
		// existing playback and menu behavior.
		if auto.Pinned || auto.Remembered || req.ResumePlayback {
			if positionalMenu(req) && len(s.nativeLocalFilesFor(ctx, req)) > 0 {
				// The streaming row is listed whoever leads Auto.
				return s.appendPositionalStreamingVersion(ctx, req, versions)
			}
			return versions
		}
		files := s.nativeLocalFilesFor(ctx, req)
		if len(files) == 0 {
			if req.StepAside && !concreteStreamingVariant(auto) {
				return s.appendStreamingVersion(ctx, req, versions)
			}
			return versions
		}
		ctx = forVersionMenu(core.WithLocalResponse(ctx))
		search := s.cachedSearchRequest(req.Title)
		decision := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
		req.Client = decision.caps
		ranked, _, err := s.rankCandidatesLocal(ctx, req, search, decision.profile, files, nil, "", false)
		ranked = s.autoVersionCandidates(req.Client, decision.profile, ranked)
		if err != nil || len(ranked) == 0 {
			return versions
		}
		local := s.moreVersionVariant(ctx, req, ranked[0].rel)
		local.ID, local.Auto = core.KindAutoVersionID, true
		versions = slices.Clone(versions)
		versions[0] = local
		// A positional (Plex) menu's rows are a function of the title's
		// release set (positional_menu.go); Auto's streaming copy follows
		// plays and readiness, so it does not become a row there.
		if concreteStreamingVariant(auto) && !positionalMenu(req) {
			auto.ID, auto.Auto = auto.Release.ID, false
			auto.Label = releaseparse.VersionLabelFromMedia(auto.Release, auto.Info)
			if !slices.ContainsFunc(versions[1:], func(v core.ReleaseVariant) bool { return v.Release.ID == auto.Release.ID }) {
				versions = append(versions, auto)
			}
		}
	}
	return s.appendStreamingVersion(ctx, req, versions)
}

func (s *Service) appendStreamingVersion(ctx context.Context, req core.ResolveRequest, versions []core.ReleaseVariant) []core.ReleaseVariant {
	if positionalMenu(req) {
		return s.appendPositionalStreamingVersion(ctx, req, versions)
	}
	if slices.ContainsFunc(versions[1:], concreteStreamingVariant) {
		return versions
	}
	ctx = forVersionMenu(core.WithLocalResponse(ctx))
	search := s.cachedSearchRequest(req.Title)
	decision := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
	req.Client = decision.caps
	profile := decision.profile
	results, _ := s.peekSearchCache(searchCacheKey(search))
	if len(results) > 0 && !usesPluginRanking(profile) {
		ranked, _, err := s.rankCandidatesLocal(ctx, req, search, profile, streamingVersionReleases(results), nil, "", false)
		for _, candidate := range s.autoVersionCandidates(req.Client, profile, ranked) {
			if err == nil && !s.VersionSourceUnavailable(req.Title.Key, candidate.rel) {
				return append(versions, s.moreVersionVariant(ctx, req, candidate.rel))
			}
		}
	}
	placeholder := core.Release{ID: core.MoreVersionsSelector}
	return append(versions, core.ReleaseVariant{
		ID: placeholder.ID, Release: placeholder, Availability: core.VersionFetch,
		Info: core.MediaInfo{Estimated: true},
	})
}

func concreteStreamingVariant(v core.ReleaseVariant) bool {
	id := v.Release.ID
	return !core.IsAutoVersionSelector(id) && !core.IsExplicitVersionSlotSelector(id) &&
		!localVersionRelease(v.Release) && v.Availability != core.VersionUnavailable
}

func (s *Service) moreVersionVariant(ctx context.Context, req core.ResolveRequest, rel core.Release) core.ReleaseVariant {
	info, ok := s.probedMediaIn(ctx, rel)
	if !ok {
		info = estimateVariantInfo(req.Title, rel, nil)
	}
	availability, note := s.classifyVariantAvailability(ctx, req.Title.Key, rel, false, true)
	return core.ReleaseVariant{
		ID: rel.ID, Release: rel, Info: info, Edition: rel.Info.Edition,
		Label:        releaseparse.VersionLabelFromMedia(rel, info),
		Availability: availability, AvailabilityNote: note,
	}
}

// appendPositionalStreamingVersion is appendStreamingVersion for a
// positional (Plex) menu. Its streaming row is the first streaming copy of
// the title's release set in the menu's stable order, whatever the search
// cache holds, a copy's readiness, the other rows or who leads Auto, and it
// takes its place in the list by that order (positionalLayout): the row
// names the same file cold and warm, before and after a restart, and only a
// copy that joins the set ahead of it can replace it. Without a streaming
// copy in the set the on-demand entry is listed last.
func (s *Service) appendPositionalStreamingVersion(ctx context.Context, req core.ResolveRequest, versions []core.ReleaseVariant) []core.ReleaseVariant {
	pool, _, _, _ := s.positionalRows(ctx, req)
	for _, c := range pool.ordered() {
		if localVersionRelease(c.rel) {
			continue
		}
		if slices.ContainsFunc(versions[1:], func(v core.ReleaseVariant) bool { return sameReleaseFile(v.Release, c.rel) }) {
			return versions
		}
		versions = append(slices.Clone(versions), s.moreVersionVariant(ctx, req, pool.offered(c.rel)))
		return positionalLayout(versions, pool.ranks, pool.leadingRow)
	}
	if slices.ContainsFunc(versions[1:], func(v core.ReleaseVariant) bool { return v.ID == core.MoreVersionsSelector }) {
		return versions
	}
	placeholder := core.Release{ID: core.MoreVersionsSelector}
	return append(versions, core.ReleaseVariant{
		ID: placeholder.ID, Release: placeholder, Availability: core.VersionFetch,
		Info: core.MediaInfo{Estimated: true},
	})
}
