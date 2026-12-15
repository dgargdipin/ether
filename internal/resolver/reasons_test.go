package resolver

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

func TestEmptyCandidateErrorPlaybackReason(t *testing.T) {
	for _, tc := range []struct {
		name     string
		results  []core.Release
		reason   string
		wantCode string
	}{
		{name: "empty search", wantCode: "no_release"},
		{name: "quality rejection", results: []core.Release{{ID: "copy"}}, reason: ReasonAboveProfileMaxResolution, wantCode: "release_unavailable"},
		{name: "wrong episode", results: []core.Release{{ID: "copy"}}, reason: "season/episode mismatch", wantCode: "no_release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var candidates []CandidateTrace
			if tc.reason != "" {
				candidates = []CandidateTrace{{Rejected: true, Reason: tc.reason}}
			}
			err := emptyCandidateError("1080p (TV)", tc.results, candidates)
			var p events.PlaybackSessionFailedPayload
			p.SetPlaybackFailureReason(err, nil)
			if !errors.Is(err, core.ErrNotAvailable) || p.ReasonCode != tc.wantCode {
				t.Fatalf("failure = %v, %+v; want unavailable with code %q", err, p, tc.wantCode)
			}
			if tc.name == "empty search" && (p.Reason != "No copy was found" || p.QualityProfile != "") {
				t.Fatalf("empty search blamed quality: %+v", p)
			}
		})
	}
}
