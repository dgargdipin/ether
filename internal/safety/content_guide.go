package safety

import (
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	GuideUnknownAllow = "allow"
	GuideUnknownBlock = "block"
	GuideUnlimited    = "unlimited"
)

var GuideCategories = []string{"sex", "violence", "profanity", "substances", "frightening", "other"}
var GuideLevels = []string{"none", "mild", "moderate", "severe", GuideUnlimited}

var guideLevelRank = map[string]int{"none": 0, "mild": 1, "moderate": 2, "severe": 3}

// GuideSeverity is the spoiler-free part of a plugin guide used for playback decisions.
type GuideSeverity struct {
	Category string `json:"category"`
	Severity string `json:"severity"`
}

type ContentGuideBlock struct {
	Category string
	Severity string
}

func (e *ContentGuideBlock) Error() string {
	if e == nil {
		return "content limit reached"
	}
	return fmt.Sprintf("blocked by content limits: %s is %s", e.Category, strings.ToLower(e.Severity))
}

func (e *ContentGuideBlock) Unwrap() error { return core.ErrPlaybackContentPolicy }

func cloneGuideLimits(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func guideLimitsForAge(age string) map[string]string {
	switch age {
	case "preschool":
		return map[string]string{"sex": "none", "violence": "none", "profanity": "none", "substances": "none", "frightening": "none", "other": "none"}
	case "teens":
		return map[string]string{"sex": "mild", "violence": "moderate", "profanity": "moderate", "substances": "mild", "frightening": "moderate", "other": "mild"}
	default:
		return map[string]string{"sex": "none", "violence": "mild", "profanity": "mild", "substances": "none", "frightening": "mild", "other": "none"}
	}
}

// ContentGuideDecision compares a plugin's already-cached response with this
// viewer's limits. The caller requests cache-only data, so this path never
// triggers metadata network traffic.
func (s *Service) ContentGuideDecision(viewer *core.User, categories []GuideSeverity, found bool) *ContentGuideBlock {
	if s == nil || viewer == nil {
		return nil
	}
	p := s.ForUser(viewer)
	if !p.ContentGuideEnabled || len(p.ContentGuideMax) == 0 {
		return nil
	}
	unknown := func(category string) *ContentGuideBlock {
		if p.ContentGuideUnknown == GuideUnknownBlock {
			return &ContentGuideBlock{Category: category, Severity: "unknown"}
		}
		return nil
	}
	if !found {
		return unknown("Parents Guide")
	}
	levels := make(map[string]string, len(categories))
	for _, item := range categories {
		levels[item.Category] = item.Severity
	}
	for category, limit := range p.ContentGuideMax {
		if limit == "" || limit == GuideUnlimited {
			continue
		}
		severity, ok := levels[category]
		if !ok || severity == "unknown" {
			if block := unknown(category); block != nil {
				return block
			}
			continue
		}
		if rank, known := guideLevelRank[strings.ToLower(severity)]; known && rank > guideLevelRank[limit] {
			return &ContentGuideBlock{Category: category, Severity: severity}
		}
	}
	return nil
}

func validGuideLimits(limits map[string]string) bool {
	if len(limits) > len(GuideCategories) {
		return false
	}
	for category, level := range limits {
		if !slices.Contains(GuideCategories, category) || !slices.Contains(GuideLevels, level) {
			return false
		}
	}
	return true
}
