package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/releasepolicy/audiotest"
)

func TestRequiredAudioVerificationInference(t *testing.T) {
	audiotest.RunVerificationCases(t, func(t *testing.T, profile core.QualityProfile, title *core.Title, rel core.Release) ([]string, bool) {
		policy, err := releasepolicy.Compile(profile.ReleaseRules)
		if err != nil {
			t.Fatal(err)
		}
		ctx := releasepolicy.Context{OriginalLanguage: originalLanguage(title)}
		result := policy.Evaluate(rel, ctx)
		return classifyAudioVerification(policy, ctx, &result, profile, title, rel)
	})
}
