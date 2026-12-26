package playback

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy/audiotest"
)

func TestRequiredAudioVerificationInference(t *testing.T) {
	audiotest.RunVerificationCases(t, func(_ *testing.T, profile core.QualityProfile, title *core.Title, rel core.Release) ([]string, bool) {
		return candidateNeedsAudioVerification(profile, title, rel)
	})
}
