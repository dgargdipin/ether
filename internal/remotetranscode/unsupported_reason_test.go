package remotetranscode

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Each rule that keeps a request off remote encoders names itself, and the
// reason is empty exactly when SupportsRequest admits the request.
func TestUnsupportedReasonNamesTheRule(t *testing.T) {
	_, _, start := fixture(t)
	base := core.HLSRequest{Decision: start.Decision}
	if reason := UnsupportedReason(base, Supported()); reason != "" || !SupportsRequest(base, Supported()) {
		t.Fatalf("baseline request: reason %q, supported %v", reason, SupportsRequest(base, Supported()))
	}
	cases := []struct {
		want string
		edit func(*core.HLSRequest)
	}{
		{"audio filters", func(r *core.HLSRequest) { r.Decision.AudioFilters = []string{"loudnorm"} }},
		{"burned subtitles", func(r *core.HLSRequest) { r.Decision.BurnSubtitles = true }},
		{"local input", func(r *core.HLSRequest) { r.InputHeaders = map[string]string{"Authorization": "x"} }},
		{"live input", func(r *core.HLSRequest) { r.LiveInput = true }},
		{"copied timestamps", func(r *core.HLSRequest) { r.CopyTimestamps = true }},
		{"slate", func(r *core.HLSRequest) { r.SlateText = []string{"Starting"} }},
		{"session identity", func(r *core.HLSRequest) { r.ManifestSessionID = "m" }},
		{"external stream", func(r *core.HLSRequest) {
			r.Info.Streams = append(r.Info.Streams, core.StreamInfo{Type: "subtitle", External: true})
		}},
	}
	for _, tc := range cases {
		r := base
		r.Decision.AudioFilters = nil
		tc.edit(&r)
		got := UnsupportedReason(r, Supported())
		if got != tc.want {
			t.Errorf("%s: reason %q", tc.want, got)
		}
		if SupportsRequest(r, Supported()) {
			t.Errorf("%s: request still supported", tc.want)
		}
	}
}
