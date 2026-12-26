package resolver

import (
	"slices"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// RankingCandidate holds the evidence already computed for a candidate. Keys
// are indexed by the complete plugin step ID.
type RankingCandidate struct {
	Index                                         int
	Release                                       core.Release
	Policy                                        releasepolicy.Result
	Verified, LanguageOK, LanguageWanted, Starved bool
	Bandwidth                                     int
	// CustomFormatScore is the release's custom format score, plugin
	// points included.
	CustomFormatScore int
	PluginKeys        map[string]int64
}

// SortRankingCandidates applies the order playback uses (ranking.go). The
// sort is stable, so equal candidates retain their input order.
func SortRankingCandidates(candidates []RankingCandidate, profile core.QualityProfile, title *core.Title) {
	if len(candidates) < 2 {
		return
	}
	rc := rankContext{profile: profile, title: title, now: time.Now(), preferRevision: profile.CustomFormatScores[core.FormatRepackProper] == 0}
	policy, _ := releasepolicy.Compile(profile.ReleaseRules)
	original := titleOriginalLanguage(title)
	policyCtx := releasepolicy.Context{OriginalLanguage: original}
	preferOriginal := original != "" && releasepolicy.PrefersOriginalAudio(profile, nil)
	wanted := wantedAudio(profile, nil, "")
	accepted := acceptedAudio(profile, nil, "", title)
	langActive := viewerLanguageActiveFor(wanted, profile, title)
	prefLang := profilePreferredLanguage(profile)
	anyLangOK := slices.ContainsFunc(candidates, func(c RankingCandidate) bool {
		return c.LanguageOK || c.LanguageWanted
	})
	converted := make([]candidate, len(candidates))
	for i, c := range candidates {
		rel := c.Release
		if rel.Info.Height == 0 && rel.Info.Source == "" && rel.Info.Title == "" && len(rel.Info.Languages) == 0 && rel.Name != "" {
			rel.Info = releaseparse.Parse(rel.Name)
		}
		polRes := c.Policy
		polHasInput := polRes.Rejected || polRes.Unknown || polRes.Fallback != 0 || len(polRes.Preferences) > 0 || len(polRes.Explanations) > 0
		if !polHasInput && policy != nil {
			polRes = policy.Evaluate(rel, policyCtx)
		}
		ruleFallback := polRes.Fallback
		var audioUnverified bool
		if polHasInput {
			polCopy := polRes
			_, audioUnverified = classifyAudioVerification(policy, policyCtx, &polCopy, profile, title, rel)
		} else {
			_, audioUnverified = classifyAudioVerification(policy, policyCtx, &polRes, profile, title, rel)
		}
		langOK := c.LanguageOK
		if !anyLangOK && title != nil {
			langOK = audioAcceptable(rel.Info, rel.SourceLanguage, accepted, title)
		} else if langOK && title != nil {
			langOK = audioAcceptable(rel.Info, rel.SourceLanguage, accepted, title)
		}
		localFirst := rel.GrantedLocalFile() && ruleFallback == 0 && (langOK || audioUnverified)
		var langMatch viewerLanguageMatch
		if langOK {
			langMatch = matchViewerLanguageFor(rel.Info, rel.SourceLanguage, wanted, profile, title)
		}
		langRank := 0
		switch {
		case langMatch.Matched:
			langRank = langMatch.Rank + 1
		case c.LanguageWanted:
			langRank = 1
		}
		trackPreference := candidateTrackPreference(rel, core.MediaInfo{}, false, nil, false, title, original, wanted, prefLang, preferOriginal, langActive, false, langMatch)
		counted := c.CustomFormatScore
		for _, pts := range c.PluginKeys {
			counted -= int(max(min(pts, maxPluginPoints), -maxPluginPoints))
		}
		belowScore := profile.MinCustomFormatScore != nil && counted < *profile.MinCustomFormatScore
		fallback := !localFirst && belowPreferredQuality(rel.Info, profile)
		seasonEvidence := title != nil && title.Season > 0 &&
			slices.Contains(rel.Info.Seasons, title.Season)
		converted[i] = candidate{
			localFirst:      localFirst,
			hybridDV:        (profile.AllowHDR || profile.AllowDolbyVision) && hasHybridDolbyVision(rel.Name, core.MediaInfo{}, false),
			seasonEvidence:  seasonEvidence,
			audioUnverified: audioUnverified,
			belowScore:      belowScore,
			counted:         counted,
			fallback:        fallback,
			rel:             rel,
			policy:          polRes,
			verified:        c.Verified,
			langOK:          langOK,
			trackPreference: trackPreference,
			langRank:        langRank,
			starved:         c.Starved,
			bandwidth:       c.Bandwidth,
			pluginKeys:      c.PluginKeys,
			cf:              c.CustomFormatScore,
			keys:            keysFor(rel, c.Starved, rc),
		}
	}
	indices := make([]int, len(candidates))
	for i := range indices {
		indices[i] = i
	}
	sort.SliceStable(indices, func(i, j int) bool {
		return compareCandidatesWithChapters(converted[indices[i]], converted[indices[j]])
	})
	sorted := make([]RankingCandidate, len(candidates))
	for i, idx := range indices {
		sorted[i] = candidates[idx]
	}
	copy(candidates, sorted)
}
