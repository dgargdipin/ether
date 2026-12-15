package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestChapterScoreOnlyBreaksRankingTies(t *testing.T) {
	profile := core.QualityProfile{CustomFormatScores: map[string]int{core.FormatChapters: 10000}}
	plain := RankingCandidate{Release: core.Release{Name: "Mad.Max.1979.1080p.WEB-DL.H264-GRP"}, LanguageOK: true}
	tagged := RankingCandidate{Release: core.Release{Name: "Mad.Max.1979.1080p.AMZN.WEB-DL.H264-GRP"}, LanguageOK: true}
	candidates := []RankingCandidate{plain, tagged}
	SortRankingCandidates(candidates, profile, nil)
	if candidates[0].Release.Name != tagged.Release.Name {
		t.Fatal("a service tag should break an otherwise equal ranking")
	}
	plain.CustomFormatScore = 1
	candidates = []RankingCandidate{tagged, plain}
	SortRankingCandidates(candidates, profile, nil)
	if candidates[0].Release.Name != plain.Release.Name {
		t.Fatal("a service tag should not override a higher format score")
	}
}
