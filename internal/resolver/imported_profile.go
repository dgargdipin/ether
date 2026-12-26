package resolver

import (
	"maps"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// cloneImportedProfile gives a plan or saved profile its own mutable settings.
func cloneImportedProfile(p core.QualityProfile) core.QualityProfile {
	p.AllowedQualities = slices.Clone(p.AllowedQualities)
	p.QualityOrder = config.CloneQualityOrder(p.QualityOrder)
	p.PreferredLanguages = slices.Clone(p.PreferredLanguages)
	p.CustomFormatScores = maps.Clone(p.CustomFormatScores)
	p.PluginScores = maps.Clone(p.PluginScores)
	for id, settings := range p.PluginScores {
		p.PluginScores[id] = slices.Clone(settings)
	}
	p.ReleaseRules = slices.Clone(p.ReleaseRules)
	for i := range p.ReleaseRules {
		rule := &p.ReleaseRules[i]
		rule.Conditions = slices.Clone(rule.Conditions)
		rule.Unless = slices.Clone(rule.Unless)
		rule.Fallback = slices.Clone(rule.Fallback)
	}
	if p.MinCustomFormatScore != nil {
		score := *p.MinCustomFormatScore
		p.MinCustomFormatScore = &score
	}
	if p.Import != nil {
		imported := *p.Import
		imported.Groups = slices.Clone(imported.Groups)
		p.Import = &imported
	}
	return p
}

// mergeRefreshedProfile updates the guide-owned settings and keeps the owner's
// local settings, including built-in and rule scores left at zero.
func mergeRefreshedProfile(saved core.QualityProfile, guide core.QualityProfile) core.QualityProfile {
	next := cloneImportedProfile(saved)
	guide = cloneImportedProfile(guide)
	next.AllowedQualities = guide.AllowedQualities
	next.QualityOrder = guide.QualityOrder
	next.MinCustomFormatScore = guide.MinCustomFormatScore
	next.MinHeight, next.MaxHeight = guide.MinHeight, guide.MaxHeight
	next.AllowHDR, next.AllowDolbyVision = guide.AllowHDR, guide.AllowDolbyVision
	next.ConfiguredMinHeight, next.ConfiguredMaxHeight, next.CeilingSource, next.SelectionKey = 0, 0, "", ""

	localScore := func(id string) bool {
		return strings.HasPrefix(id, core.BuiltinFormatPrefix) || strings.HasPrefix(id, core.RuleFormatPrefix)
	}
	scores := guide.CustomFormatScores
	maps.DeleteFunc(scores, func(id string, _ int) bool { return localScore(id) })
	for id, score := range saved.CustomFormatScores {
		if localScore(id) {
			if scores == nil {
				scores = make(map[string]int)
			}
			scores[id] = score
		}
	}
	if len(scores) == 0 {
		scores = nil
	}
	next.CustomFormatScores = scores
	return next
}
