package resolver

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func applyReleaseNumbering(req core.SearchRequest, numbering core.ReleaseNumbering) core.SearchRequest {
	req.DisableSeasonSplits = req.DisableSeasonSplits || numbering.Explicit || numbering.CanonicalOnly
	candidate := req
	candidate.AltSeason, candidate.AltEpisode = 0, 0
	candidate.ReleaseAliases = numbering.Aliases
	candidate.EpisodeCrosswalk = numbering.Crosswalk
	req.EpisodeCrosswalk = numbering.Crosswalk
	aliases := core.EpisodeAliases(candidate)
	if len(aliases) > 0 || numbering.PackTargetsKnown {
		req.ReleaseAliases = aliases
		req.ReleasePackTargets = numbering.PackTargets
		req.ReleaseNumberingKnown = true
		req.AltSeason, req.AltEpisode = 0, 0
		if len(aliases) > 0 {
			req.AltSeason, req.AltEpisode = aliases[0].Season, aliases[0].Episode
		}
	}
	return req
}

func numberedShow(req core.SearchRequest) bool {
	return req.IDs.TMDB > 0 || (req.EpisodeSource == core.MetadataTVDB && req.ArrTitleKey.Kind() == core.KindShow)
}

func (s *Service) crosswalkRequest(ctx context.Context, req core.SearchRequest, cachedOnly bool) core.SearchRequest {
	if s.episodeCrosswalk == nil || req.Type != core.TypeEpisode || req.EpisodeCrosswalk != nil {
		return req
	}
	if numbering, err := s.episodeCrosswalk(ctx, req, cachedOnly); err == nil && numbering.Crosswalk != nil {
		req = applyReleaseNumbering(req, numbering)
		if len(numbering.Crosswalk.Safe) == 0 && numbering.Crosswalk.AirDate != "" && req.CanSearchByAirDate() {
			req.Daily = true
		}
	}
	return req
}

func (s *Service) numberedRequest(ctx context.Context, req core.SearchRequest, cachedOnly bool) core.SearchRequest {
	req = s.crosswalkRequest(ctx, req, true)
	if req.EpisodeCrosswalk != nil {
		return req
	}
	if s.episodeNumbering == nil || req.Type != core.TypeEpisode || !numberedShow(req) {
		return req
	}
	numbering, err := s.episodeNumbering(ctx, req, cachedOnly)
	req.DisableSeasonSplits = req.DisableSeasonSplits || numbering.Explicit || numbering.CanonicalOnly
	if err != nil {
		core.NoteKeepEvidenceGap(ctx)
	} else if req.EpisodeSource != core.MetadataTVDB {
		req = applyReleaseNumbering(req, numbering)
	}
	return req
}

// explicitNumberedRequest applies an owner-chosen episode group ("group" mode)
// up front so canonical and alias routes are queried and matched together.
// Automatic XEM discovery remains lazy unless canonical season-numbered
// discovery fails to settle the episode.
func (s *Service) explicitNumberedRequest(ctx context.Context, req core.SearchRequest) core.SearchRequest {
	cacheOnly := core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx) || core.CachedIndexerSearch(ctx)
	req = s.crosswalkRequest(ctx, req, cacheOnly)

	if s.episodeNumbering == nil || req.Type != core.TypeEpisode || !numberedShow(req) || req.ReleaseNumberingKnown ||
		core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx) {
		return req
	}
	numbering, err := s.episodeNumbering(ctx, req, true)
	req.DisableSeasonSplits = req.DisableSeasonSplits || numbering.Explicit || numbering.CanonicalOnly
	if err != nil || !numbering.Explicit || req.EpisodeSource == core.MetadataTVDB {
		return req
	}
	if len(numbering.Aliases) == 0 {
		numbering, err = s.episodeNumbering(ctx, req, false)
		if err != nil {
			return req
		}
	}
	return applyReleaseNumbering(req, numbering)
}

// Canonical discovery gets the first chance to settle automatic numbering:
// neither background/detail discovery nor an explicit canonical season match
// loads XEM. Season-less absolute releases ("Show - 750") do not prove season
// numbering, so automatic mode still checks XEM and owner-chosen groups always
// query both forms.
//
// The canonical and alias queries are one logical search: it asks the
// search-time cache-hint plugins once, when it completes.
func (s *Service) searchWithNumbering(ctx context.Context, req *core.SearchRequest, fresh bool) ([]core.Release, bool, error) {
	ctx, gather, owner := core.WithSearchGather(ctx)
	results, cached, err := s.searchNumbered(ctx, req, fresh)
	if err == nil {
		// Inside the gather: the later-season queries are part of this search.
		results = s.addSeasonSplit(ctx, *req, results)
	}
	if owner && err == nil {
		s.finishSearch(ctx, *req, results, gather)
	}
	return results, cached, err
}

func (s *Service) searchNumbered(ctx context.Context, req *core.SearchRequest, fresh bool) ([]core.Release, bool, error) {
	*req = s.explicitNumberedRequest(ctx, *req)
	req.Daily = req.Daily || s.dailyShows.known(*req, s.now)
	results, cached, err := s.searchCached(ctx, *req, fresh)
	if err == nil && ctx.Err() == nil && !req.Daily && s.dailyShows.known(*req, s.now) {
		req.Daily = true
		// The numbered answer established the broadcast naming pattern.
		// Run the dated search even on the first discovery of the show.
		dateCtx := context.WithValue(ctx, searchPreparationKey{}, (*searchPreparation)(nil))
		dateCtx = context.WithValue(dateCtx, liveSearchContextKey{}, (*liveSearch)(nil))
		extra, extraCached, extraErr := s.searchCached(dateCtx, *req, fresh)
		if extraErr != nil {
			core.NoteSearchIncomplete(ctx)
			return results, cached, nil
		}
		results, cached = append(results, novelReleases(results, extra)...), cached && extraCached
	}
	if err != nil || ctx.Err() != nil || req.Type != core.TypeEpisode || req.ReleaseNumberingKnown ||
		core.SpeculativeIndexerWork(ctx) && !core.CompleteDetailSearch(ctx) || core.IsBackgroundCheck(ctx) {
		return results, cached, err
	}
	for _, r := range results {
		if canonicalNumberingMatch(r, *req) {
			return results, cached, nil
		}
	}
	mapped := s.numberedRequest(ctx, *req, false)
	if !mapped.ReleaseNumberingKnown {
		return results, cached, nil
	}
	*req = mapped
	if mapped.AltEpisode == 0 {
		return results, cached, nil
	}
	// Reuse already returned releases before spending any further indexer calls.
	results = s.normalizeSearchResults(mapped, append([]core.Release(nil), results...))
	for _, r := range results {
		if aliasNumberingMatch(r, mapped) {
			return results, cached, nil
		}
	}
	// Keep canonical identity and the existing both-numbering indexer plumbing.
	// Progressive preparation belongs to the canonical search and must not
	// validate mapped candidates using its original episode numbers.
	aliasOnly := mapped
	aliasOnly.ReleaseAliasesOnly = true
	ctx = context.WithValue(ctx, searchPreparationKey{}, (*searchPreparation)(nil))
	extra, extraCached, extraErr := s.searchCached(ctx, aliasOnly, fresh)
	if extraErr != nil {
		// The alias answer is missing: nothing found proves absence, but
		// the canonical results still stand for the search-time ask.
		core.NoteSearchIncomplete(ctx)
		return results, cached, nil
	}
	return append(results, novelReleases(results, extra)...), cached && extraCached, nil
}

func numberingTitleMatches(rel core.Release, req core.SearchRequest) bool {
	match, conflict := releaseparse.CompareTitleIDs(rel.ReportedTitleIDs(), req.IDs)
	if conflict {
		return false
	}
	if match && titleMismatchRecoverable(rel.Info.Title, nil, req) {
		return true
	}
	return releaseparse.TitleMatchesAny(rel.Info, req.Title, req.AlternativeTitles) ||
		(req.OriginalTitle != "" && releaseparse.TitleMatches(rel.Info, req.OriginalTitle)) ||
		(req.EnglishTitle != "" && releaseparse.TitleMatches(rel.Info, req.EnglishTitle))
}

// A different show's same-numbered result cannot settle this show's lookup,
// and season-less absolute releases ("Show - 750") leave season numbering
// undecided so XEM/TVDB aliases can still be discovered and matched.
func canonicalNumberingMatch(rel core.Release, req core.SearchRequest) bool {
	if len(rel.Info.Seasons) == 0 || !numberingTitleMatches(rel, req) {
		return false
	}
	if rel.Info.FullSeason {
		return packCoversSeasonCour(rel.Info, req)
	}
	return releaseparse.EpisodeMatches(rel.Info, req.Season, req.Episode)
}

func aliasNumberingMatch(rel core.Release, req core.SearchRequest) bool {
	if len(rel.Info.Seasons) == 0 || !numberingTitleMatches(rel, req) {
		return false
	}
	if rel.Info.FullSeason {
		_, _, ok := packNumbers(rel.Info, req)
		return ok
	}
	for _, n := range core.EpisodeAliases(req) {
		if releaseparse.EpisodeMatches(rel.Info, n.Season, n.Episode) {
			return true
		}
	}
	return false
}

func crosswalkEpisodeMatches(rel core.Release, req core.SearchRequest) bool {
	rules := req.EpisodeCrosswalk
	info := rel.Info
	if info.AirDate == "" {
		info.AirDate = releaseparse.Parse(rel.Name).AirDate
	}
	if releaseparse.AbsoluteConflict(info, rules.Absolute) {
		return false
	}
	if rules.Title != "" && !releaseparse.EpisodeTitleMatches(rel.Name, rules.Title) {
		return false
	}
	return releaseparse.EpisodeMatchesRequest(info, req) ||
		releaseparse.CrosswalkEpisodeEvidence(info, rel.Name, rules)
}

func exactRequestedEpisode(rel core.Release, req core.SearchRequest) bool {
	if req.EpisodeCrosswalk != nil {
		return crosswalkEpisodeMatches(rel, req)
	}
	return releaseparse.ExactNumberedEpisode(rel.Name, rel.Info, req.Season, req.Episode)
}

// A season label shared by both layouts cannot settle a file coordinate.
// Keep such packs eligible only if the file picker has independent evidence
// it can require from the contents.
func crosswalkPackNumbers(info core.ReleaseInfo, req core.SearchRequest) ([]core.EpisodeNumber, bool) {
	if info.Cour != 0 {
		return nil, false
	}
	covers := func(n core.EpisodeNumber) bool {
		return packCoversSeason(info, n.Season) && (len(info.Episodes) == 0 || slices.Contains(info.Episodes, n.Episode))
	}
	var possible []core.EpisodeNumber
	for _, n := range req.EpisodeCrosswalk.Possible {
		if covers(n) {
			possible = append(possible, n)
		}
	}
	if len(possible) == 1 && slices.Contains(req.ReleasePackTargets, possible[0]) {
		return possible, false
	}
	if req.EpisodeCrosswalk.Title != "" || req.EpisodeCrosswalk.AirDate != "" {
		return possible, len(possible) > 0
	}
	return nil, false
}

// File rules in remembered packs must still match the current metadata.
func sameCrosswalkPack(rel core.Release, req core.SearchRequest) bool {
	numbers, needsEvidence := crosswalkPackNumbers(rel.Info, req)
	current := rel.Target.CrosswalkPack
	if !needsEvidence {
		return current == nil
	}
	return current != nil && slices.Equal(current.Possible, numbers) &&
		current.Title == req.EpisodeCrosswalk.Title && current.AirDate == req.EpisodeCrosswalk.AirDate &&
		current.ExpectedDate == req.EpisodeCrosswalk.ExpectedDate
}
