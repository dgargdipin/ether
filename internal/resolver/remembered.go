package resolver

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// RememberedReleaseAllowed rechecks identity at use time, without searching or
// probing. A previous successful open is not evidence that a namesake belongs
// to this title. Strict pins remain the owner's explicit identity decision; a
// preferred pin is rechecked like any remembered source, since normal ranking
// can replace it.
func (s *Service) RememberedReleaseAllowed(ctx context.Context, t *core.Title, rel core.Release) bool {
	if t == nil {
		return false
	}
	if rel.Target != nil && rel.Target.OwnerOverride {
		return s.SourceOverrideID(core.ResolveRequest{Title: t}) == rel.ID
	}
	pin, pinned := s.PinFor(t.Key)
	if pinned && !pin.Fallback && pin.Release.ID == rel.ID {
		_, reason := s.BroadcastReleaseMatch(ctx, t, rel)
		return reason == ""
	}
	if s.rejectedFor(t.Key, rel) {
		return false
	}
	req := s.numberedRequest(ctx, s.searchRequest(ctx, t), true)
	req = s.withBroadcastEpisodes(ctx, req, []core.Release{rel})
	if req.Type == core.TypeMovie {
		rel = withMovieSourceIdentity(rel)
	}
	if rel.Info.Title == "" {
		rel.Info = releaseparse.Parse(rel.Name)
	}
	var anime *animeReleaseIdentity
	if req.AnimeNames() != nil {
		identified := identifyAnimeRelease(ctx, rel, req)
		anime = &identified
		rel.Info = anime.info
	}
	if req.Type == core.TypeEpisode {
		season, episode := releaseNumbers(rel, req)
		if anime != nil && anime.fileEpisode > 0 && req.EpisodeCrosswalk == nil {
			season, episode = req.Season, anime.fileEpisode
		}
		if rel.Target != nil {
			if rel.Target.SeasonSplit {
				if !seasonSplitTarget(rel, req) {
					return false
				}
			} else if req.EpisodeCrosswalk != nil && rel.Info.FullSeason && !sameCrosswalkPack(rel, req) {
				return false
			} else if rel.Target.Season != season || rel.Target.Episode != episode ||
				(rel.Target.CanonicalEpisode > 0 && (rel.Target.CanonicalSeason != req.Season || rel.Target.CanonicalEpisode != req.Episode)) {
				return false
			}
		}
		// Cached torrent descriptors must carry today's file-selection target.
		if rel.Protocol == core.ProtocolTorrent && t.ShowYear > 0 && (rel.Target == nil || rel.Target.ShowYear != t.ShowYear || rel.Target.EpisodeTitle != t.Title) {
			return false
		}
	}
	identity := s.localEpisodeIdentity(ctx, t, req, []core.Release{rel})
	candidateReq, _, _ := identity.seasonRequest(rel, t, req)
	if identity.reject(rel, t, candidateReq) != "" {
		return false
	}
	if !core.LocalResponse(ctx) {
		s.prepareSeriesYears(ctx, t, req, []core.Release{rel})
		s.prepareTitleIDVerifications(ctx, t, req, s.catalogLanguage(), []core.Release{rel})
	}
	// Read the verdicts of the lane that just prepared them.
	keep := core.KeepWork(ctx)
	rel = s.applyVerifiedTitleIDsFor(keep, rel, t, req)
	// An ID-only copy must compete with the current pool before it can play.
	if checkIdentityMetadata(rel, t, candidateReq, s.catalogLanguage(), func(y int) bool { return s.seriesYearAcceptedFor(keep, t.ShowKey, y) }, s.metadataTitleMatches(rel, req), nil, anime) != "" {
		return false
	}
	if check := s.movieTitleCheck(ctx, t, candidateReq); check != nil && check(rel) {
		return false
	}
	if req.Type == core.TypeEpisode && (identity.shared(req) || s.hasSeriesNamesake(ctx, t, req)) {
		evidence := identity.evidence(rel, t, candidateReq)
		// Old indexer IDs may have been copied from the query. Contradictory
		// regional evidence needs positive identity evidence before reuse.
		if evidence == "" && episodeNamesakeConflict(rel, t, candidateReq) {
			return false
		}
		return evidence != ""
	}
	return true
}

func episodeNamesakeConflict(rel core.Release, t *core.Title, req core.SearchRequest) bool {
	return episodeRegionConflict(rel, t) && episodeSeriesYearFor(rel, t, req) == 0 && !releaseparse.EpisodeTitleEvidence(rel.Name, req.EpisodeTitle) && !releaseparse.EpisodeMatchesAirDate(rel.Info, req.Released)
}
