package collections

import (
	"context"
	"regexp"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
)

type describeAudienceKey struct{}

var (
	childAudience = regexp.MustCompile(`(?i)\b(?:kid[- ](?:friendly|safe)|child[- ](?:friendly|safe)|family[- ](?:friendly|safe)|for (?:(?:the|my|our|young|two|three) )*(?:kids?|children|grandkids|grandchildren|toddlers|preschoolers|families|(?:whole |entire )?family)|(?:kids?|children)(?:['’]s?)? (?:ages?|movies|films|shows|tv)|(?:family (?:movies|films|shows|tv|movie night)|(?:whole|entire) family)|(?:children|kids|grandkids|grandchildren)\s+\d|^(?:kids|children|grandkids|grandchildren|family)[.!]?$|(?:toddlers|preschoolers))\b`)
	ageList       = regexp.MustCompile(`(?i)\b(?:ages?|children|kids|grandkids|grandchildren)\s*(?:aged?\s+|:\s*)?(\d{1,2}(?:\s*(?:,\s*(?:and\s+)?|and\s+|[&/–-]\s*)\d{1,2})*)\b`)
	yearOld       = regexp.MustCompile(`(?i)\b(\d{1,2})[- ]years?[- ]olds?\b`)
	ageNumber     = regexp.MustCompile(`\d+`)
	veryYoung     = regexp.MustCompile(`(?i)\b(?:toddlers|preschoolers|preschool)\b`)
)

// WithDescribeAudience retains an age limit across requests that refine a draft.
// Only the owner's words establish the audience.
func WithDescribeAudience(ctx context.Context, requests []string) context.Context {
	ceiling := ""
	for _, request := range requests {
		ages := yearOld.FindAllStringSubmatch(request, -1)
		if !childAudience.MatchString(request) && len(ages) == 0 && ceiling == "" {
			continue
		}
		if ceiling == "" {
			ceiling = "PG"
		}
		for _, group := range append(ages, ageList.FindAllStringSubmatch(request, -1)...) {
			for _, age := range ageNumber.FindAllString(group[1], -1) {
				n, _ := strconv.Atoi(age)
				if n < 7 {
					ceiling = "G"
				}
			}
		}
		if veryYoung.MatchString(request) {
			ceiling = "G"
		}
	}
	if ceiling == "" {
		return ctx
	}
	return context.WithValue(ctx, describeAudienceKey{}, ceiling)
}

func applyDescribeAudience(ctx context.Context, spec *core.CollectionSpec) {
	ceiling, _ := ctx.Value(describeAudienceKey{}).(string)
	if ceiling == "" {
		return
	}
	genres := []string{"Animation", "Family"}
	allowed := []string{"G"}
	if ceiling == "PG" {
		allowed = append(allowed, "PG")
	}
	if spec.Match == MatchAny && len(spec.Rules) > 0 {
		// Exclusions apply to every title even when an unrelated rule matches.
		spec.Exclude = append(spec.Exclude, mkRule("contentRating", "notIn", allowed), mkRule("genre", "notIn", genres))
	} else {
		spec.Rules = append(spec.Rules, mkRule("contentRating", "in", allowed), mkRule("genre", "in", genres))
	}
	spec.Exclude = append(spec.Exclude, mkRule("genre", "in", []string{"Reality", "Talk", "News", "Soap"}))
}
