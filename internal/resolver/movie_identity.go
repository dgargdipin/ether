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

// withMovieSourceIdentity refreshes stored title evidence when the raw name
// contains an indexed subject or damaged dash that older parsers did not read.
func withMovieSourceIdentity(rel core.Release) core.Release {
	name := releaseparse.SourceFilename(rel.Name)
	if name == rel.Name {
		return rel
	}
	info := releaseparse.Parse(name)
	if rel.Info.Title == "" {
		rel.Info = info
	} else {
		rel.Info.Title, rel.Info.Year = info.Title, info.Year
	}
	return rel
}

// MovieReleaseTitleConflicts guards playback that can reuse a previously
// chosen release without ranking it again.
func (s *Service) MovieReleaseTitleConflicts(ctx context.Context, t *core.Title, rel core.Release) bool {
	if t == nil || t.Type != core.TypeMovie {
		return false
	}
	req := searchRequestFor(t)
	rel = withMovieSourceIdentity(rel)
	if rel.Info.Title == "" {
		rel.Info = releaseparse.Parse(rel.Name)
	}
	keep := core.KeepWork(ctx)
	rel = s.applyVerifiedTitleIDsFor(keep, rel, t, req)
	if s.checkReleaseIdentity(keep, rel, t, req, false, nil).reason != "" {
		return true
	}
	check := s.movieTitleCheck(ctx, t, req)
	return check != nil && check(rel)
}

// movieTitleCheck shares the local lookup budget and verdicts across a ranking
// pass and its retry. Catalogue errors leave the other identity checks in charge.
// Keep has no latency budget: it asks the local catalogue every time, and an
// answer it cannot get withholds the ranking until a later pass.
func (s *Service) movieTitleCheck(ctx context.Context, t *core.Title, req core.SearchRequest) func(core.Release) bool {
	if s.movieTitleConflict == nil || t.Key.Kind() != core.KindMovie || req.Type != core.TypeMovie {
		return nil
	}
	keep := core.KeepWork(ctx)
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
		if !keep && remaining <= 0 || ctx.Err() != nil {
			core.NoteKeepEvidenceGap(ctx)
			return false
		}
		start := time.Now()
		lookupCtx, cancel := ctx, context.CancelFunc(func() {})
		if !keep {
			lookupCtx, cancel = context.WithTimeout(ctx, remaining)
		}
		conflict, err := s.movieTitleConflict(lookupCtx, t.Key, info.Title, info.Year)
		cancel()
		remaining -= time.Since(start)
		if err != nil {
			core.NoteKeepEvidenceGap(ctx)
		}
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
