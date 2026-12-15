package resolver

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

const movieTitleLookupBudget = 75 * time.Millisecond

// MovieReleaseTitleConflicts guards playback that can reuse a previously
// chosen release without ranking it again.
func (s *Service) MovieReleaseTitleConflicts(ctx context.Context, t *core.Title, rel core.Release) bool {
	if t == nil || t.Type != core.TypeMovie {
		return false
	}
	check := s.movieTitleCheck(ctx, t, searchRequestFor(t))
	return check != nil && check(rel)
}

// movieTitleCheck shares the local lookup budget and verdicts across a ranking
// pass and its retry. Catalogue errors leave the other identity checks in charge.
func (s *Service) movieTitleCheck(ctx context.Context, t *core.Title, req core.SearchRequest) func(core.Release) bool {
	if s.movieTitleConflict == nil || t.Key.Kind() != core.KindMovie || req.Type != core.TypeMovie {
		return nil
	}
	type namedYear struct {
		name string
		year int
	}
	var checked map[namedYear]bool
	remaining := movieTitleLookupBudget
	return func(rel core.Release) bool {
		if rel.OwnerMatch && vault.KeyOf(rel) != "" {
			return false
		}
		info := rel.Info
		if info.Title == "" {
			info = releaseparse.Parse(rel.Name)
			rel.Info = info
		}
		if info.Year <= 0 || releaseparse.IsObfuscated(info.Title) || movieNameMatches(info, t, req) || s.metadataTitleMatches(rel, req) {
			return false
		}
		key := namedYear{info.Title, info.Year}
		if conflict, ok := checked[key]; ok {
			return conflict
		}
		if remaining <= 0 || ctx.Err() != nil {
			return false
		}
		start := time.Now()
		lookupCtx, cancel := context.WithTimeout(ctx, remaining)
		conflict, err := s.movieTitleConflict(lookupCtx, t.Key, info.Title, info.Year)
		cancel()
		remaining -= time.Since(start)
		if checked == nil {
			checked = make(map[namedYear]bool)
		}
		checked[key] = err == nil && conflict
		return checked[key]
	}
}

func movieNameMatches(info core.ReleaseInfo, t *core.Title, req core.SearchRequest) bool {
	if releaseparse.TitleMatches(info, req.Title) || releaseparse.TitleMatches(info, t.Title) {
		return true
	}
	names := expectedTitlesFor(t, req)
	stripped, hasLanguage := releaseparse.StripTrailingLanguage(info.Title)
	return slices.ContainsFunc(names, func(want string) bool {
		return releaseparse.TitleMatches(info, want) || (hasLanguage && releaseparse.TitlesMatch(stripped, want))
	}) || (hasLanguage && releaseparse.TitlesMatch(stripped, t.Title))
}
