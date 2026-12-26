package resolver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// ResolveSourceProfile looks up the quality profile for a plugin source query.
// An empty name selects the owner's Default profile, then the first
// configured profile.
func ResolveSourceProfile(q config.Quality, name string) (core.QualityProfile, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		if p, ok := core.FindProfile(q.Profiles, q.Default); ok {
			return p, nil
		}
		if len(q.Profiles) > 0 {
			return q.Profiles[0], nil
		}
		return defaultProfile(), nil
	}
	if p, ok := core.FindProfile(q.Profiles, trimmed); ok {
		return p, nil
	}
	for _, p := range q.Profiles {
		if strings.EqualFold(p.Name, trimmed) {
			return p, nil
		}
	}
	switch strings.ToLower(trimmed) {
	case core.MediaMovie, core.MediaTV:
		return evaluate(q, core.ClientCaps{}, nil, mediaTarget(trimmed)).choice.profile, nil
	}
	return core.QualityProfile{}, fmt.Errorf("%w: %q", ErrUnknownProfile, trimmed)
}

// ScoreSourceCandidates converts indexer search results into plugin
// SourceCandidates, populating Score, Resolution, Source and Codec on video
// release names against the requested (or owner default) quality profile and
// leaving those fields empty on non-video candidates. When s is nil, built-in
// default quality settings are used.
func ScoreSourceCandidates(ctx context.Context, s *Service, profileName string, rels []core.Release) ([]core.SourceCandidate, error) {
	var (
		q      config.Quality
		rcfg   config.Resolver
		scorer *FormatScorer
		now    time.Time
	)
	if s != nil {
		s.cfgMu.RLock()
		q = s.quality
		rcfg = s.rcfg
		scorer = s.scorer
		scorerErr := s.scorerErr
		s.cfgMu.RUnlock()
		if scorerErr != nil {
			return nil, scorerErr
		}
		now = s.now()
	} else {
		def := config.Defaults("")
		q = def.Quality
		rcfg = def.Resolver
		var err error
		scorer, err = NewFormatScorer(rcfg.CustomFormats)
		if err != nil {
			return nil, err
		}
		now = time.Now()
	}

	profile, err := ResolveSourceProfile(q, profileName)
	if err != nil {
		return nil, err
	}
	if len(rels) == 0 {
		return []core.SourceCandidate{}, nil
	}

	var policy *releasepolicy.Policy
	if s != nil {
		policy, err = s.compileRules(profile.ReleaseRules)
	} else {
		policy, err = releasepolicy.Compile(profile.ReleaseRules)
	}
	if err != nil {
		return nil, err
	}

	var hot RankingSession
	if s != nil && usesPluginRanking(profile) {
		hot = s.rankingSession(ctx, core.ClientCaps{})
		if hot != nil {
			defer hot.Close()
		}
	}

	preferRevision := !scorer.scoresRevision(profile.CustomFormatScores)
	usenetBackoff := s != nil && s.usenetBackingOff()
	out := make([]core.SourceCandidate, len(rels))

	const (
		rejectedTier = iota
		backoffTier
		fallbackTier
		acceptedTier
	)
	type videoSlot struct {
		idx  int
		tier int
		rank candidate
	}
	var videos []videoSlot

	for i, rel := range rels {
		rel = normalizeSourceRelease(rel)
		if s.ExecutableRelease(rel) {
			out[i] = core.SourceCandidate{Title: rel.Name, Score: new(-1)}
			continue
		}
		cand := core.SourceCandidate{
			InfoHash:  rel.InfoHash,
			Magnet:    rel.MagnetURL,
			Title:     rel.Name,
			Size:      rel.Size,
			Seeders:   rel.Seeders,
			Cached:    len(rel.DebridCached) > 0,
			Indexer:   rel.Indexer,
			IndexerID: rel.IndexerID,
			Category:  rel.Category,
		}
		switch rel.Protocol {
		case core.ProtocolTorrent:
			cand.TorrentURL = rel.NZBURL
		case core.ProtocolUsenet:
			cand.NZBURL = rel.NZBURL
		}
		if !releaseparse.IsVideoRelease(rel.Name) {
			out[i] = cand
			continue
		}

		info := releaseparse.Parse(rel.Name)
		rel.Info = info
		cand.Resolution = info.Height
		cand.Source = string(info.Source)
		cand.Codec = info.VideoCodec

		var policyCtx releasepolicy.Context
		if hot != nil {
			verified := false
			if s != nil {
				verified = s.recentlyVerifiedKeys(ctx, s.allVerificationKeys(rel))
			}
			policyCtx.ExternalMatch = func(r core.Release, c core.ReleaseCondition) (bool, bool) {
				return hot.Match(r, c, verified)
			}
		}
		policyResult := policy.Evaluate(rel, policyCtx)
		hardSubbed := releaseparse.HardSubbed(rel.Name)
		if rcfg.HardSubtitles != "allow" && hardSubbed {
			policyResult.Fallback += 100
		}

		rejected := isRejectedSourceRelease(s, rel, profile, rcfg, policyResult, hardSubbed)
		pastRet := s != nil && s.pastRetention(rel, now)
		sc, serr := scoreReleaseWith(scorer, rel, profile, core.ClientCaps{}, nil, policyResult, formatFacts{pastRetention: pastRet})
		if serr != nil {
			if errors.Is(serr, errFormatTimeout) {
				rejected = true
			} else {
				return nil, serr
			}
		}
		for _, match := range sc.matches {
			if core.CountsTowardMinimum(match.ID) && match.Score <= -10000 {
				rejected = true
				break
			}
		}

		belowScore := profile.MinCustomFormatScore != nil && sc.counted < *profile.MinCustomFormatScore
		belowQuality := belowPreferredQuality(info, profile)
		tier := acceptedTier
		switch {
		case rejected:
			tier = rejectedTier
		case usenetBackoff && rel.Protocol == core.ProtocolUsenet:
			tier = backoffTier
		case belowScore || belowQuality || policyResult.Fallback > 0:
			tier = fallbackTier
		}
		keys := rankKeys{
			height:   info.Height,
			position: core.QualityPosition(profile.QualityOrder, info, info.Height),
		}
		if preferRevision {
			keys.revision = revisionRank(info)
		}
		out[i] = cand
		videos = append(videos, videoSlot{
			idx:  i,
			tier: tier,
			rank: candidate{
				rel:             rel,
				keys:            keys,
				cf:              sc.total,
				counted:         sc.counted,
				belowScore:      belowScore,
				fallback:        belowQuality,
				policy:          policyResult,
				preferredStereo: releaseparse.IsStereo(info.Stereo3D) && (profile.ThreeDMode == core.ThreeDPrefer || profile.ThreeDMode == core.ThreeDRequire),
			},
		})
	}

	if hot != nil && len(videos) > 0 {
		videoRels := make([]core.Release, len(videos))
		verified := make([]bool, len(videos))
		for i, v := range videos {
			videoRels[i] = v.rank.rel
		}
		if s != nil {
			vmap := s.verifiedReleases(ctx, videoRels)
			for i, r := range videoRels {
				verified[i] = vmap[r.ID]
			}
		}
		steps := make([]string, 0, len(profile.PluginScores))
		for step := range profile.PluginScores {
			if core.IsPluginRankingStep(step) {
				steps = append(steps, step)
			}
		}
		slices.Sort(steps)
		for _, step := range steps {
			keys := hot.Rank(step, profile.PluginScores[step], videoRels, verified)
			if len(keys) != len(videos) {
				continue
			}
			for i, key := range keys {
				points := int(max(min(key, maxPluginPoints), -maxPluginPoints))
				videos[i].rank.cf += points
			}
		}
	}

	compare := func(a, b videoSlot) int {
		if a.tier != b.tier {
			return cmp.Compare(b.tier, a.tier)
		}
		if order := compareFallbackRanks(a.rank, b.rank); order != 0 {
			return order
		}
		return compareQualityRanks(a.rank, b.rank)
	}
	// Assign an ordinal to each distinct rank, from lowest to highest.
	// Keep rejected and fallback scores negative and write into the original rows.
	slices.SortFunc(videos, func(a, b videoSlot) int { return compare(b, a) })
	ordinal := 1
	for i, v := range videos {
		if i > 0 && compare(videos[i-1], v) != 0 {
			ordinal++
		}
		score := ordinal
		if v.tier != acceptedTier {
			score -= len(videos) + 1
		}
		out[v.idx].Score = &score
	}
	return out, nil
}

// normalizeSourceRelease gives rules and candidate output the same transport.
func normalizeSourceRelease(rel core.Release) core.Release {
	rel.InfoHash = strings.ToLower(strings.TrimSpace(rel.InfoHash))
	rel.MagnetURL = strings.TrimSpace(rel.MagnetURL)
	rel.NZBURL = strings.TrimSpace(rel.NZBURL)
	magnetLink := newznab.IsMagnetLink(rel.NZBURL)
	if rel.Protocol == "" && (rel.InfoHash != "" || rel.MagnetURL != "" || magnetLink) {
		rel.Protocol = core.ProtocolTorrent
	}
	if rel.Protocol == core.ProtocolTorrent {
		if magnetLink {
			if rel.MagnetURL == "" {
				rel.MagnetURL = rel.NZBURL
			}
			if rel.InfoHash == "" {
				rel.InfoHash = newznab.InfoHashFromMagnet(rel.NZBURL)
			}
			rel.NZBURL = ""
		}
		if rel.InfoHash == "" && rel.MagnetURL != "" {
			rel.InfoHash = newznab.InfoHashFromMagnet(rel.MagnetURL)
		}
	}
	return rel
}

func isRejectedSourceRelease(s *Service, rel core.Release, profile core.QualityProfile, rcfg config.Resolver, policyResult releasepolicy.Result, hardSubbed bool) bool {
	stereo := releaseparse.IsStereo(rel.Info.Stereo3D)
	if stereo && (profile.ThreeDMode == "" || profile.ThreeDMode == core.ThreeDOff) ||
		!stereo && profile.ThreeDMode == core.ThreeDRequire ||
		rcfg.HardSubtitles == "exclude" && hardSubbed {
		return true
	}
	if rel.Password && rel.Protocol == core.ProtocolTorrent {
		return true
	}
	if s != nil && (s.isBadRelease(rel) || s.recentlyFailedRelease(rel)) {
		return true
	}
	if policyResult.Rejected {
		return true
	}
	for _, term := range rcfg.BlockedTerms {
		if releaseparse.KeywordMatch(rel.Name, term) {
			return true
		}
	}
	for _, g := range rcfg.BlockedGroups {
		if g != "" && strings.EqualFold(rel.Info.Group, g) {
			return true
		}
	}
	if sourceSuitability(rel, nil, profile, false) != "" {
		return true
	}
	lowerName := strings.ToLower(rel.Name)
	for _, tok := range strings.FieldsFunc(lowerName, func(r rune) bool {
		return r == '.' || r == '-' || r == '_' || r == ' '
	}) {
		if tok == "sample" {
			return true
		}
	}
	return rejectPolicy(rel, &core.Title{}, profile, core.ClientCaps{}, false, false) != ""
}
