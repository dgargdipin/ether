package resolver

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"sync"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func episodic(e animemap.Entry) bool { return animemap.EpisodicKind(e.Kind) }

func sharedID(a, b map[string]int64) bool {
	for db, id := range a {
		if id > 0 && b[db] == id {
			return true
		}
	}
	return false
}

func targetEntries(entries []animemap.Entry, req core.SearchRequest) []animemap.Entry {
	return animemap.SeasonEpisodeEntries(entries, req)
}

func (s *Service) cachedAnimeEntries(req core.SearchRequest) ([]animemap.Entry, uint64) {
	if !req.AnimeEpisode() || s == nil {
		return nil, 0
	}
	mapper, ok := s.animeIDs.(interface {
		EntriesCached(core.SearchRequest) ([]animemap.Entry, uint64)
	})
	if !ok {
		return nil, 0
	}
	return mapper.EntriesCached(req)
}

func (s *Service) withAnimeNames(ctx context.Context, req core.SearchRequest, t *core.Title) core.SearchRequest {
	if !req.AnimeEpisode() || req.AnimeNames() != nil && !core.KeepWork(ctx) {
		return req
	}
	var entries []animemap.Entry
	var generation uint64
	if core.KeepWork(ctx) {
		if m, ok := s.animeIDs.(interface {
			EntriesMemory(core.SearchRequest) ([]animemap.Entry, uint64)
		}); ok {
			req = req.WithAnimeNames(nil)
			entries, generation = m.EntriesMemory(req)
			if generation == 0 && req.EffectiveEpisodeOrder().Kind == core.OrderAired {
				core.NoteKeepEvidenceGap(ctx)
				if !core.LocalResponse(ctx) && s.bgCtx != nil {
					s.enqueueSeaDexMapping(true, seaDexLookupKey(req), req)
				}
			}
		}
	} else {
		entries, generation = s.cachedAnimeEntries(req)
	}
	targets := targetEntries(entries, req)
	if len(targets) == 0 {
		return req
	}
	var target, opening []string
	for _, e := range targets {
		target = append(target, e.Names...)
	}
	base := baseSeriesTitles(t, req)
	// The opening entry often carries aliases for the whole show. Protect
	// those from sibling vetoes without admitting them as new aliases.
	for _, e := range entries {
		if episodic(e) && e.Season == 1 && req.Season != 1 && e.Offset == 0 {
			opening = append(opening, e.Names...)
		}
	}
	if len(target) == 0 && !slices.ContainsFunc(entries, func(e animemap.Entry) bool { return len(e.Names) > 0 }) {
		return req
	}
	protected := append(base, target...)
	aliases := slices.Clone(req.AlternativeTitles)
	if t != nil {
		aliases = append(aliases, t.ShowAlternativeTitles...)
	}
	// An episode subtitle on its own is never a series alias.
	episodeTitle := releaseparse.NormalizeTitle(req.EpisodeTitle)
	aliases = slices.DeleteFunc(aliases, func(name string) bool {
		return episodeTitle != "" && releaseparse.NormalizeTitle(name) == episodeTitle
	})
	span := animeTitleSpan(entries, targets, base, opening)
	known := make(map[string]bool)
	for _, e := range entries {
		for _, name := range e.Names {
			known[animeTitleKey(name)] = true
		}
	}
	for _, name := range base {
		known[animeTitleKey(name)] = true
	}
	readTitle := func(title string) bool {
		for _, form := range animeNameForms(title, 0) {
			if key := animeTitleKey(form); key != "" && known[key] {
				return true
			}
		}
		return false
	}
	classify := func(info core.ReleaseInfo, extraAliases []string, seasonSuffix bool) (bool, string) {
		season := 0
		if seasonSuffix {
			season = req.Season
		}
		stems := animeNameForms(info.Title, season)
		// Inspect the unshortened stem first. A catalogue alias or a
		// stripped season suffix cannot override a distinctive sibling.
		for _, stem := range animeNameForms(info.Title, 0) {
			if _, _, sibling := span(stem); sibling != "" {
				return false, sibling
			}
		}
		for _, stem := range stems {
			if matchedAnimeName(stem, protected) != "" {
				return true, ""
			}
			if episodeTitle == "" || releaseparse.NormalizeTitle(stem) != episodeTitle {
				info.Title = stem
				if matchesAlternativeTitle(info, aliases) || matchesAlternativeTitle(info, extraAliases) {
					return true, ""
				}
			}
		}
		return false, ""
	}
	// A batch repeatedly sees the same series stems across release groups.
	// Bound the per-request cache; full or long keys simply use the matcher.
	type key struct {
		stem         string
		seasonSuffix bool
	}
	type evidence struct {
		target  bool
		sibling string
	}
	var mu sync.Mutex
	seen := map[key]evidence{}
	match := func(info core.ReleaseInfo, candidate core.SearchRequest) (bool, string) {
		k := key{info.Title, req.Season >= 2 && len(info.Seasons) == 0 && (len(info.Episodes) > 0 || info.AirDate != "")}
		if !slices.Equal(candidate.AlternativeTitles, req.AlternativeTitles) {
			return classify(info, candidate.AlternativeTitles, k.seasonSuffix)
		}
		mu.Lock()
		hit, ok := seen[k]
		mu.Unlock()
		if ok {
			return hit.target, hit.sibling
		}
		allowed, foreign := classify(info, nil, k.seasonSuffix)
		if len(k.stem) <= 512 {
			mu.Lock()
			if len(seen) < 256 {
				seen[k] = evidence{allowed, foreign}
			}
			mu.Unlock()
		}
		return allowed, foreign
	}
	return req.WithAnimeNames(&core.AnimeEntryNames{Generation: generation, Offset: targets[0].Offset, Known: readTitle, Match: match, Span: span, Hash: s.animeHashMatcher(entries, targets)})
}

func animeNameForms(name string, season int) []string {
	forms := []string{name}
	if stripped, ok := releaseparse.StripTrailingLanguage(name); ok {
		forms = append(forms, stripped)
	}
	if stripped, ok := stripTrailingSeasonNumber(name, season); ok {
		forms = append(forms, stripped)
	}
	return forms
}

func matchedAnimeName(stem string, names []string) string {
	for _, name := range names {
		if name != "" && releaseparse.EpisodeSeriesMatches(stem, name) {
			return name
		}
	}
	return ""
}

// Exact single-episode coordinates can come from the indexer for an obfuscated NZB.
func animeNamelessEpisode(rel core.Release, req core.SearchRequest) bool {
	i := rel.Info
	return !i.FullSeason && slices.Equal(i.Seasons, []int{req.Season}) && slices.Equal(i.Episodes, []int{req.Episode}) &&
		releaseparse.SeriesTitleUnknown(i.Title) && !slices.ContainsFunc([]string{rel.Name, rel.TorrentName, rel.FileName}, func(raw string) bool {
		return raw != "" && !releaseparse.SeriesTitleUnknown(releaseparse.Parse(raw).Title)
	})
}

func animeStemlessMatch(rel core.Release, req core.SearchRequest) bool {
	want := releaseparse.NormalizeTitle(req.EpisodeTitle)
	if want == "" {
		return false
	}
	for _, name := range []string{rel.Name, rel.FileName} {
		parts := stemlessEpisode().FindStringSubmatch(name)
		if len(parts) > 0 && releaseparse.NormalizeTitle(parts[1]) == want &&
			releaseparse.ExactNumberedEpisode(name, releaseparse.Parse(name), req.Season, req.Episode) {
			return true
		}
	}
	return false
}

var stemlessEpisode = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)^s[0-9]+e[0-9]+[ ._-]+(.+?)(?: +\[(?:[0-9a-f]{8}|[0-9]{3,4}p)\])*(?:\.(?:mkv|mp4|avi|webm|m4v))?$`)
})

const deferredAnimeEpisode = "episode identified only by ID; awaiting completed search"

// finalAnimeEpisode runs after the named slate and rescue have been exhausted.
// Recheck the full pool because health limits can leave named candidates untried.
func (s *Service) finalAnimeEpisode(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, results []core.Release, route *usenetRouting, trace *Trace, searchedFeed bool) (*core.Resolution, error) {
	traces := trace.Candidates
	if route != nil && !route.only {
		if !route.fallback {
			route.completedAnimePool = &results
			return nil, nil
		}
		if route.completedAnimePool == nil {
			return nil, nil
		}
		results = append(slices.Clone(results), novelReleases(results, *route.completedAnimePool)...)
		traces = slices.Concat(route.first.Candidates, traces)
		ctx = context.WithValue(ctx, usenetRoutingKey{}, (*usenetRouting)(nil))
	}
	if !slices.ContainsFunc(traces, func(c CandidateTrace) bool { return c.animeDeferred }) {
		return nil, nil
	}
	if !searchedFeed && s.discovered != nil {
		feed := filterOutPlaceholders(s.discovered(ctx, req.Title))
		core.NotePrivate(ctx, feed)
		results = append(slices.Clone(results), novelReleases(results, feed)...)
	}
	req.Prefer = ""
	req.Exclude = slices.Clone(req.Exclude)
	for _, c := range traces {
		if c.Attempted && c.Rejected && (c.err == nil || permanentGrabFailure(c.err) || errors.Is(c.err, core.ErrNotCached)) {
			req.Exclude = append(req.Exclude, c.ReleaseID)
		}
	}
	cands, _, err := s.rankCandidatesWith(ctx, req, search, profile, expandReleaseFallbacks(results), trace, "", rankEnv{animeIDOnly: new(bool)})
	if err != nil || len(cands) == 0 {
		return nil, err
	}
	idx, payload, err := s.validateCandidates(ctx, cands, trace, s.resolverCfg().HealthRace)
	if err != nil || idx < 0 {
		return nil, err
	}
	return s.acceptResolution(ctx, req.Title.Key, cands, idx, payload, trace), nil
}
