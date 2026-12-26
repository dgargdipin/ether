package plex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Plex for Roku re-requests a progressive start.mkv with "Range: bytes=N-"
// after playback starts. A live remux answers 416 and the first connection
// keeps playing, so the refusal must not be recorded as a failed play.
func TestRangeRefusalOnProgressiveStartIsNotAFailedPlay(t *testing.T) {
	cases := []struct {
		name       string
		rangeHdr   string
		mediaError string
		status     int
		wantReport bool
	}{
		{"roku range check", "bytes=2996-", "range_while_streaming", http.StatusRequestedRangeNotSatisfiable, false},
		{"fresh or replaced stream", "bytes=2996-", "", http.StatusRequestedRangeNotSatisfiable, true},
		{"initial range", "bytes=0-", "", http.StatusRequestedRangeNotSatisfiable, true},
		{"416 without a range", "", "", http.StatusRequestedRangeNotSatisfiable, true},
		{"other failure with a range", "bytes=2996-", "range_while_streaming", http.StatusServiceUnavailable, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			reporter := &watchlistPlaybackReporter{fakePlayback: f.playback}
			f.srv.setPlayback(reporter)

			key := core.EpisodeKey(48891, 1, 15)
			r := httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/start.mkv?path=/library/metadata/"+key.String()+"&session=roku", nil)
			if tc.rangeHdr != "" {
				r.Header.Set("Range", tc.rangeHdr)
			}
			if !isPlayAttemptRequest(r) {
				t.Fatal("start.mkv should be a play attempt request")
			}
			r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, &Request{User: &core.User{ID: 7}, ClientID: "roku-client"}))

			h := http.Header{}
			if tc.mediaError != "" {
				h.Set("X-Ether-Media-Error", tc.mediaError)
			}
			f.srv.reportPlayResponseFailure(r, tc.status, h, &playAttempt{})
			if got := reporter.err != nil; got != tc.wantReport {
				t.Fatalf("reported failure = %v (%v), want %v", got, reporter.err, tc.wantReport)
			}
		})
	}
}
