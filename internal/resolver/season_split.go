package resolver

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// Some series are one season on TMDB while releases number a later part as a
// season of its own, in one of two ways: counting again from E01, or keeping
// the episode count running (S02E13 for the thirteenth episode). The same name
// can then mean two episodes, so a release is only accepted for an episode when
// its number has a single reading, its episode title says so, or other episodes
// published the same way show which count it uses.

type seasonSplitKey struct{}

type splitPreference struct {
	language, original string
	key                core.RatingKey
}

// withSeasonSplit lets a search for one title widen to later-season numbers: it
// is for Play and the owner's release search, which can afford the queries. It
// notes the viewer's first audio language, so results lacking it are widened too.
func withSeasonSplit(ctx context.Context, wanted []string, t *core.Title) context.Context {
	pref := splitPreference{original: originalLanguage(t)}
	if t != nil {
		pref.key = t.Key
	}
	if len(wanted) > 0 {
		pref.language = wanted[0]
	}
	return context.WithValue(ctx, seasonSplitKey{}, pref)
}

type splitMetadata struct {
	parts   []core.SeasonSplit
	expires time.Time
	pending bool
}

// cachedSplitMetadata queues cold TMDB and catalogue reads on the resolver
// lifetime. A Play never waits for these reads, even on the first miss.
func (s *Service) cachedSplitMetadata(ctx context.Context, req core.SearchRequest, missing bool) core.SeasonSplit {
	show := req.IDs.TMDB
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	now := s.now()
	if entry := s.splitMetadata[show]; now.Before(entry.expires) {
		for _, part := range entry.parts {
			if req.Episode > part.Offset && req.Episode <= part.Offset+part.Length {
				return part
			}
		}
		return core.SeasonSplit{}
	} else if entry.pending {
		if missing {
			core.NoteSearchIncomplete(ctx)
		}
		return core.SeasonSplit{}
	}
	if s.bgClosed {
		return core.SeasonSplit{}
	}
	if missing {
		core.NoteSearchIncomplete(ctx)
	}
	if s.splitLoads >= 2 {
		return core.SeasonSplit{}
	}
	if s.splitMetadata == nil {
		s.splitMetadata = make(map[int64]splitMetadata)
	}
	s.splitMetadata[show] = splitMetadata{pending: true}
	s.splitLoads++
	s.bgWG.Add(1)
	go s.loadSplitMetadata(show)
	return core.SeasonSplit{}
}

func (s *Service) loadSplitMetadata(show int64) {
	defer s.bgWG.Done()
	ctx, cancel := context.WithTimeout(s.bgCtx, 10*time.Second)
	defer cancel()
	parts, err := s.seasonSplits(ctx, show)
	ttl := 10 * time.Minute
	if err != nil {
		s.log.Debug("season split unavailable", "show", show, "err", err)
		ttl = time.Minute
		parts = nil
	}
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	s.splitLoads--
	now := s.now()
	s.splitMetadata[show] = splitMetadata{parts: parts, expires: now.Add(ttl)}
	// Keep pending entries separate from the evictable working set.
	if len(s.splitMetadata) >= 256 {
		for key, entry := range s.splitMetadata {
			if !entry.pending && (!now.Before(entry.expires) || len(s.splitMetadata) >= 192) {
				delete(s.splitMetadata, key)
			}
		}
	}
}

// splitStyle is how releases published alike count the later season.
type splitStyle int

const (
	styleUnknown splitStyle = iota
	styleRestarts
	styleContinues
	styleMixed
)

// splitNumber is the episode number of a single-episode release of this series
// in the later season.
func splitNumber(rel core.Release, req core.SearchRequest, split core.SeasonSplit) (int, bool) {
	info := rel.Info
	if info.FullSeason || info.Cour > 0 || len(info.AbsoluteEpisodes) > 0 ||
		len(info.Seasons) != 1 || info.Seasons[0] != split.Season || len(info.Episodes) != 1 ||
		!numberingTitleMatches(rel, req) ||
		!releaseparse.SeriesYearMatches(episodeSeriesYearFor(rel, nil, req), req.Year) {
		return 0, false
	}
	return info.Episodes[0], true
}

// splitReadings are the catalogue episodes number n can mean: counting again
// from the part's first episode, and counting on. Zero means not possible.
func splitReadings(n int, split core.SeasonSplit) (restarts, continues int) {
	if n >= 1 && n <= split.Length {
		restarts = split.Offset + n
	}
	if n > split.Offset && n <= split.Offset+split.Length {
		continues = n
	}
	return restarts, continues
}

// splitStyles learns each naming style's count from the numbers that have only
// one reading.
func splitStyles(req core.SearchRequest, split core.SeasonSplit, evidence []core.Release) map[string]splitStyle {
	styles := map[string]splitStyle{}
	for _, rel := range evidence {
		n, ok := splitNumber(rel, req, split)
		if !ok || rel.Info.Group == "" {
			continue
		}
		restarts, continues := splitReadings(n, split)
		style, subtitle, ok := releaseparse.EpisodeNameParts(rel.Name)
		if !ok {
			continue
		}
		titled := 0
		if subtitle != "" {
			titled = titledEpisode(rel.Name, req, split)
		}
		var seen splitStyle
		switch {
		case restarts > 0 && (titled == restarts || (subtitle == "" && continues == 0)):
			seen = styleRestarts
		case continues > 0 && (titled == continues || (subtitle == "" && restarts == 0)):
			seen = styleContinues
		default:
			continue
		}
		if prev := styles[style]; prev != styleUnknown && prev != seen {
			seen = styleMixed
		}
		styles[style] = seen
	}
	return styles
}

// titledEpisode returns 0 for no title evidence and -1 for conflicting titles.
func titledEpisode(name string, req core.SearchRequest, split core.SeasonSplit) int {
	matched := 0
	if releaseparse.EpisodeTitleEvidence(name, req.EpisodeTitle) || releaseparse.EpisodeTitleEvidence(name, split.Titles[req.Episode]) {
		matched = req.Episode
	}
	for episode, title := range split.Titles {
		if episode != req.Episode && releaseparse.EpisodeTitleEvidence(name, title) {
			if matched != 0 {
				return -1
			}
			matched = episode
		}
	}
	return matched
}

// provesSplitEpisode reports that a later-season release is the requested
// episode and cannot reasonably be another one.
func provesSplitEpisode(rel core.Release, req core.SearchRequest, split core.SeasonSplit, styles map[string]splitStyle) bool {
	n, ok := splitNumber(rel, req, split)
	if !ok {
		return false
	}
	restarts, continues := splitReadings(n, split)
	if restarts != req.Episode && continues != req.Episode {
		return false
	}
	if rel.Info.AirDate != "" && !req.Released.IsZero() && !releaseparse.EpisodeMatchesAirDate(rel.Info, req.Released) {
		return false
	}
	if split.RequireTitle {
		return titledEpisode(rel.Name, req, split) == req.Episode
	}
	style, subtitle, styled := releaseparse.EpisodeNameParts(rel.Name)
	if !styled || subtitle != "" {
		switch titledEpisode(rel.Name, req, split) {
		case req.Episode:
			return true
		case 0:
		default:
			return false
		}
	}
	if restarts == 0 || continues == 0 {
		return true
	}
	// Both counts are possible. A title that is not recognised may well name
	// the other episode, so only an untitled name follows its style.
	if !styled || subtitle != "" || rel.Info.Group == "" {
		return false
	}
	switch styles[style] {
	case styleRestarts:
		return restarts == req.Episode
	case styleContinues:
		return continues == req.Episode
	}
	return false
}

// seasonSplitTarget reports a release already proven to be the requested
// episode under a later season's number in the same episode order.
func seasonSplitTarget(rel core.Release, req core.SearchRequest) bool {
	t := rel.Target
	if t == nil || !t.SeasonSplit || req.Type != core.TypeEpisode || req.Season != 1 || req.Episode <= 1 ||
		req.DisableSeasonSplits ||
		t.EpisodeOrder.Normalized() != req.EffectiveEpisodeOrder() ||
		t.CanonicalSeason != req.Season || t.CanonicalEpisode != req.Episode ||
		t.Season <= req.Season || t.Episode <= 0 {
		return false
	}
	info := rel.Info
	if info.Title == "" {
		info = releaseparse.Parse(rel.Name)
	}
	return !info.FullSeason && info.Cour == 0 && len(info.AbsoluteEpisodes) == 0 &&
		len(info.Seasons) == 1 && info.Seasons[0] == t.Season && len(info.Episodes) == 1 && info.Episodes[0] == t.Episode
}

// targetSeasonSplit aims a proven release at its own number, keeping the
// catalogue identity and episode order for playback's file checks.
func targetSeasonSplit(rel core.Release, req core.SearchRequest) core.Release {
	aliased := req
	aliased.AltSeason, aliased.AltEpisode = 0, 0
	aliased.ReleaseAliases = []core.EpisodeNumber{{Season: rel.Info.Seasons[0], Episode: rel.Info.Episodes[0]}}
	aliased.ReleasePackTargets, aliased.ReleaseNumberingKnown = nil, false
	aliased.Cour, aliased.CourEpisode, aliased.CourTVDBSeason, aliased.CourTVDBEpisode = 0, 0, 0, 0
	rel = withTarget(rel, aliased)
	rel.Target.SeasonSplit = true
	rel.Target.EpisodeOrder = req.EffectiveEpisodeOrder()
	return rel
}

// addProvenSplit returns results with the releases in evidence that are proven
// to be the requested episode, only those in language when one is given. It
// never removes or re-judges anything else.
func addProvenSplit(req core.SearchRequest, split core.SeasonSplit, results, evidence []core.Release, audio splitPreference) []core.Release {
	styles := splitStyles(req, split, evidence)
	out := slices.Clone(results)
	for _, rel := range evidence {
		if !audio.matches(rel) || !provesSplitEpisode(rel, req, split, styles) {
			continue
		}
		i := slices.IndexFunc(out, func(r core.Release) bool { return r.ID == rel.ID })
		switch {
		case i < 0:
			out = append(out, targetSeasonSplit(rel, req))
		case canRetargetSplit(out[i], req):
			out[i] = targetSeasonSplit(rel, req)
		}
	}
	return out
}

// canRetargetSplit keeps releases already matched by existing numbering intact.
func canRetargetSplit(rel core.Release, req core.SearchRequest) bool {
	return !seasonSplitTarget(rel, req) && !episodeMatchesRequest(rel.Info, req) &&
		!(rel.Info.FullSeason && packCoversSeasonCour(rel.Info, req))
}

// servesViewer reports that results already hold this episode, in language
// when one is given.
func (s *Service) servesViewer(results []core.Release, req core.SearchRequest, audio splitPreference) bool {
	rcfg := s.resolverCfg()
	for _, rel := range results {
		targeted := withTarget(rel, req)
		if s.isBadRelease(targeted) || (rel.ID != targeted.ID && s.isBadRelease(rel)) || s.rejectedFor(audio.key, targeted) {
			continue
		}
		if slices.ContainsFunc(rcfg.BlockedTerms, func(term string) bool { return releaseparse.KeywordMatch(rel.Name, term) }) ||
			slices.ContainsFunc(rcfg.BlockedGroups, func(group string) bool { return group != "" && strings.EqualFold(rel.Info.Group, group) }) {
			continue
		}
		if !numberingTitleMatches(rel, req) || canRetargetSplit(rel, req) {
			continue
		}
		if !releaseparse.SeriesYearMatches(episodeSeriesYearFor(rel, nil, req), req.Year) {
			continue
		}
		if audio.matches(rel) {
			return true
		}
	}
	return false
}

func (p splitPreference) matches(rel core.Release) bool {
	if len(rel.Info.Languages) == 0 && p.original != "" &&
		releaseparse.LanguageMatch(p.original, p.language) != releaseparse.LanguageNoMatch {
		return true
	}
	return p.language == "" || slices.ContainsFunc(rel.Info.Languages, func(l string) bool {
		return releaseparse.LanguageMatch(l, p.language) != releaseparse.LanguageNoMatch
	})
}

// addSeasonSplit lets a later-season release compete at the same rank as
// the displayed episode. Keep the broader discovery for missing episodes or
// audio, where sibling releases can resolve ambiguous numbering.
func (s *Service) addSeasonSplit(ctx context.Context, req core.SearchRequest, results []core.Release) []core.Release {
	audio, wanted := ctx.Value(seasonSplitKey{}).(splitPreference)
	if !wanted || req.Type != core.TypeEpisode || req.Season != 1 || req.Episode <= 1 ||
		req.DisableSeasonSplits || !numberedShow(req) || req.AttachedKey != 0 || req.ManualQuery != "" ||
		core.SpeculativeIndexerWork(ctx) && !core.CompleteDetailSearch(ctx) || core.IsBackgroundCheck(ctx) || core.IsBackgroundAnalysis(ctx) ||
		core.LocalResponse(ctx) || core.CachedIndexerSearch(ctx) || ctx.Err() != nil {
		return results
	}
	write := s.beginSearchWrite(req)
	defer s.endSearchWrite(write)
	order := req.EffectiveEpisodeOrder()
	var split core.SeasonSplit
	var alreadyServes bool
	if order.Source == core.MetadataTVDB {
		if s.localSeasonSplit != nil {
			split, _ = s.localSeasonSplit(ctx, req)
		}
	} else if order == (core.EpisodeOrder{Source: core.MetadataTMDB, Kind: core.OrderAired}) && s.seasonSplits != nil {
		// A previous season-wide search already looked for both readings.
		if slices.ContainsFunc(results, func(rel core.Release) bool {
			return seasonSplitTarget(rel, req) && s.servesViewer([]core.Release{rel}, req, audio)
		}) {
			return results
		}
		alreadyServes = s.servesViewer(results, req, audio)
		split = s.cachedSplitMetadata(ctx, req, !alreadyServes)
	}
	if split.Season <= 1 {
		return results
	}
	if order.Source == core.MetadataTVDB || alreadyServes {
		return s.searchSplitLabels(ctx, req, split, results, write)
	}
	if core.SearchCoverageFrom(ctx).Incomplete() {
		return results
	}
	if gather := core.SearchGatherFrom(ctx); gather != nil && gather.Incomplete() {
		return results
	}
	var only splitPreference
	if s.servesViewer(results, req, splitPreference{key: audio.key}) {
		only = audio
	}
	evidence := slices.Clone(results)
	out := addProvenSplit(req, split, results, evidence, only)
	// These queries are extra: neither progressive preparation, which judges
	// by the catalogue numbers, nor the title's availability depends on them.
	extra := context.WithValue(ctx, searchPreparationKey{}, (*searchPreparation)(nil))
	extra = context.WithValue(extra, liveSearchContextKey{}, (*liveSearch)(nil))
	extra, cancel := context.WithTimeout(extra, 2*time.Second)
	defer cancel()
	season := core.AliasSearchRequest(req, core.EpisodeNumber{Season: split.Season})
	season.EpisodeTitle = ""
	season.Released = time.Time{}
	searches := []func(context.Context) []core.Release{
		func(ctx context.Context) []core.Release {
			found, _, err := s.searchCached(ctx, season, false)
			if err != nil {
				return nil
			}
			return found
		},
		func(ctx context.Context) []core.Release { return s.searchSeasonPacks(ctx, season, false) },
		func(ctx context.Context) []core.Release {
			return s.searchRescueRows(ctx, req, false, "|split-rescue")
		},
	}
	for _, search := range searches {
		if extra.Err() != nil || s.servesViewer(out, req, audio) {
			break
		}
		searchCtx, _ := core.WithSearchCoverage(extra)
		evidence = append(evidence, novelReleases(evidence, search(searchCtx))...)
		out = addProvenSplit(req, split, results, evidence, only)
	}
	s.keepSeasonSplit(req, out, write)
	return out
}

// searchSplitLabels spends one numbered search on each possible reading.
func (s *Service) searchSplitLabels(ctx context.Context, req core.SearchRequest, split core.SeasonSplit, results []core.Release, write *searchWrite) []core.Release {
	restarted := req.Episode - split.Offset
	if restarted <= 0 || restarted > split.Length {
		return results
	}
	extra := context.WithValue(ctx, searchPreparationKey{}, (*searchPreparation)(nil))
	extra = context.WithValue(extra, liveSearchContextKey{}, (*liveSearch)(nil))
	extra, cancel := context.WithTimeout(extra, 2*time.Second)
	defer cancel()
	evidence := slices.Clone(results)
	for _, episode := range [...]int{restarted, req.Episode} {
		if extra.Err() != nil {
			break
		}
		query := core.AliasSearchRequest(req, core.EpisodeNumber{Season: split.Season, Episode: episode})
		query.AbsoluteEpisode = 0
		query.ManualQuery = fmt.Sprintf("%s S%02dE%02d", req.Title, split.Season, episode)
		searchCtx, _ := core.WithSearchCoverage(extra)
		found, _, err := s.searchCached(searchCtx, query, false)
		if err == nil {
			evidence = append(evidence, novelReleases(evidence, found)...)
		} else {
			core.NoteSearchIncomplete(ctx)
		}
	}
	out := addProvenSplit(req, split, results, evidence, splitPreference{})
	s.keepSeasonSplit(req, out, write)
	return out
}

// keepSeasonSplit stores proven releases with the episode's cached search, so
// the version picker and later plays see them without asking again.
func (s *Service) keepSeasonSplit(req core.SearchRequest, results []core.Release, write *searchWrite) {
	key := searchCacheKey(req)
	changed := false
	var joined []core.Release
	s.mu.Lock()
	if e, ok := s.searchCache[key]; ok && !e.forgotten && !write.forgotten {
		merged := slices.Clone(e.results)
		for _, rel := range results {
			if !seasonSplitTarget(rel, req) {
				continue
			}
			i := slices.IndexFunc(merged, func(r core.Release) bool { return r.ID == rel.ID })
			switch {
			case i < 0:
				merged = append(merged, rel)
			case canRetargetSplit(merged[i], req):
				merged[i] = rel
			default:
				continue
			}
			changed = true
		}
		if changed {
			e.results = merged
			s.searchCache[key] = e
			if e.completeForVersionSlots() {
				joined = merged
			}
		}
	}
	s.mu.Unlock()
	if changed {
		s.unionReleaseSet(req.ItemKey, joined)
		s.InvalidateDetailVariants()
	}
}
