package transcode

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// Karaoke and animated signs repeat one line as many touching events.
func TestMergeRepeatedCues(t *testing.T) {
	s := time.Second
	in := []subtitles.Cue{
		{Start: 0, End: 2 * s, Text: "Shinzou wo sasageyo"},
		{Start: 1 * s, End: 2 * s, Text: "Dedicate your hearts"},
		{Start: 2 * s, End: 3 * s, Text: "Shinzou wo sasageyo"},
		{Start: 2500 * time.Millisecond, End: 4 * s, Text: "Shinzou wo sasageyo"},
		{Start: 6 * s, End: 7 * s, Text: "Shinzou wo sasageyo"},
	}
	got := mergeRepeatedCues(in)
	if len(got) != 3 || got[0].End != 4*s || got[1].Text != "Dedicate your hearts" || got[2].Start != 6*s {
		t.Fatalf("merged %+v", got)
	}
}

// The karaoke cleanup applies to ASS and SSA renditions only. A SubRip or
// WebVTT track that repeats a line in touching cues keeps every cue.
func TestHLSTextFragmentMergesRepeatsOnlyForASS(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{})
	repeated := []subtitles.Cue{
		{Start: 0, End: time.Second, Text: "Shinzou wo sasageyo"},
		{Start: time.Second, End: 2 * time.Second, Text: "Shinzou wo sasageyo"},
	}
	for _, tc := range []struct {
		codec string
		cues  int
	}{{"ass", 1}, {"ssa", 1}, {"subrip", 2}, {"webvtt", 2}} {
		s := &Session{m: m, segDur: 4 * time.Second, sessionDelivery: sessionDelivery{done: []map[int]bool{{0: true}}, changed: make(chan struct{})}}
		s.textSubtitleSource, s.textSubtitleStreams = "release-"+tc.codec, []int{3}
		s.info = core.MediaInfo{Size: 1 << 30, Duration: time.Hour, Streams: []core.StreamInfo{{Index: 3, Type: "subtitle", Codec: tc.codec}}}
		if err := persistTextCuesFile(s.textSubtitleDir(3), 0, repeated); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		s.ServeTextSubtitleSegment(rec, httptest.NewRequest(http.MethodGet, "/00000.vtt", nil), 3, 0)
		if got := strings.Count(rec.Body.String(), "-->"); rec.Code != http.StatusOK || got != tc.cues {
			t.Errorf("%s fragment: %d with %d cues, want %d:\n%s", tc.codec, rec.Code, got, tc.cues, rec.Body.String())
		}
	}
}
