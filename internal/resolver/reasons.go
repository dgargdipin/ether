package resolver

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Rejection reasons for the resolution ceiling and floor and pre-probe file
// gates, shown in decision traces and the explain output.
const (
	ReasonAboveProfileMaxResolution = "above profile max resolution"
	ReasonAboveClientMaxResolution  = "above client max resolution"
	ReasonBelowProfileMinResolution = "below profile min resolution"
	ReasonNotAVideoFile             = "not a video file"
	ReasonNeedsVideoTranscode       = "needs a video transcode, and transcoding is off"
)

// emptyCandidateError distinguishes search results from the quality rules
// that made a copy ineligible.
func emptyCandidateError(profile string, results []core.Release, candidates []CandidateTrace) error {
	if len(results) == 0 {
		return core.ErrNoCopyFound
	}
	allWrongTitle := len(candidates) > 0
	for _, c := range candidates {
		allWrongTitle = allWrongTitle && c.Rejected && titleMismatchReason(c.Reason)
		if !c.Rejected {
			continue
		}
		switch c.Reason {
		case ReasonAboveProfileMaxResolution, ReasonBelowProfileMinResolution,
			"quality excluded by imported profile", "profile requires 3D",
			reasonDolbyVision, reasonHDR, "size too small for runtime", "size too large for runtime",
			"cam not allowed", "screener not allowed":
			return &core.NoProfileReleaseError{Profile: profile}
		}
		if strings.HasPrefix(c.Reason, "blocked custom format: ") || strings.HasPrefix(c.Reason, "release preference: ") {
			return &core.NoProfileReleaseError{Profile: profile}
		}
	}
	if allWrongTitle {
		return core.ErrReleaseIdentity
	}
	return core.ErrNotAvailable
}

func titleMismatchReason(reason string) bool {
	return strings.HasPrefix(reason, "title mismatch") || strings.HasSuffix(reason, "title identifier mismatch") ||
		reason == "episode title mismatch" || reason == "special identity mismatch"
}
