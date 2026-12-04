package transcode

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestReplayOpeningSurvivesSessionCleanup(t *testing.T) {
	runner := newFakeRunner()
	m := newTestManager(t, runner, config.Transcode{})
	req := remuxRequest(t, "first-play", 10*time.Minute)
	req.Decision = core.Decision{
		Kind: core.DecisionRemux, Container: ContainerMPEGTS, VideoCopy: true,
		AudioCodec: "aac", AudioStream: 1, SubtitleStream: -1,
	}
	req.ReplaySource, req.StartupSegments, req.LazyStart = "source-a", 4, true
	first := startSession(t, m, req)
	for n := range replayOpeningCount {
		if err := os.WriteFile(first.trackSegPath(0, n), []byte(fmt.Sprintf("opening-%d", n)), 0o600); err != nil {
			t.Fatal(err)
		}
		first.done[0][n] = true
	}
	first.playbackDelivered = true
	first.replayProbe.origin = &copyOpening{next: time.Second}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first.dir); !os.IsNotExist(err) {
		t.Fatalf("first session directory survived retirement: %v", err)
	}
	damageProbes := func() int {
		runner.mu.Lock()
		defer runner.mu.Unlock()
		n := 0
		for _, args := range runner.runCalls {
			if argValue(args, "-f") == "null" && argValue(args, "-frames:v") == "24" {
				n++
			}
		}
		return n
	}
	firstProbes := damageProbes()
	if firstProbes == 0 {
		t.Fatal("first play skipped the copy damage check")
	}

	req.SessionID = "second-play"
	replay := startSession(t, m, req)
	if damageProbes() != firstProbes {
		t.Fatal("replay repeated the damage check on the same source")
	}
	if replay.replayProbe.origin == nil || replay.replayProbe.origin.next != time.Second {
		t.Fatal("replay lost the verified copy origin")
	}
	if replay.mediaGeneration == first.mediaGeneration || len(replay.replaySegments) != 4 {
		t.Fatal("replay did not attach completed media to a fresh session")
	}
	for n := range replayOpeningCount {
		rec := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodHead, fmt.Sprintf("/seg/%d", n), nil)
		replay.ServeSegment(rec, mediaRequest(replay, request, n), n)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Length") != "9" {
			t.Fatalf("cached segment %d: status %d, headers %v", n, rec.Code, rec.Header())
		}
	}
	if runner.startCount() != 0 {
		t.Fatal("cache lookup or HEAD started an encoder")
	}
	if rec := get(t, replay, 0); rec.Code != http.StatusOK || rec.Body.String() != "opening-0" {
		t.Fatalf("first GET did not serve cached bytes: %d %q", rec.Code, rec.Body.String())
	}
	if runner.startCount() != 1 || replay.runSeq != 1 {
		t.Fatal("first GET did not start one continuation from the opening")
	}

	differentSource, differentAudio := req, req
	differentSource.SessionID, differentSource.ReplaySource = "revision", "source-b"
	differentAudio.SessionID, differentAudio.Decision.AudioStream = "audio", 2
	for _, changed := range []core.HLSRequest{differentSource, differentAudio} {
		if next := startSession(t, m, changed); len(next.replaySegments) > 0 {
			t.Fatalf("%s reused a different opening", changed.SessionID)
		}
	}
	if damageProbes() <= firstProbes {
		t.Fatal("a different source bypassed the copy damage check")
	}
}

func TestShortCopyOpening(t *testing.T) {
	points := []core.KeyframePoint{{Time: 2 * time.Second}, {Time: 4 * time.Second}, {Time: 6 * time.Second}, {Time: 8 * time.Second}}
	want := []time.Duration{2 * time.Second, 2 * time.Second, 2 * time.Second, 2 * time.Second}
	if got := shortCopyOpening(points, nil, 4*time.Second, 4); !slices.Equal(got, want) {
		t.Fatalf("opening cuts = %v, want %v", got, want)
	}
	existing := []time.Duration{2 * time.Second}
	if got := shortCopyOpening(points[:2], existing, 4*time.Second, 4); !slices.Equal(got, existing) {
		t.Fatalf("partial keyframe index changed the existing opening: %v", got)
	}
	points = []core.KeyframePoint{{Time: time.Second}, {Time: 5 * time.Second}, {Time: 6 * time.Second}, {Time: 8 * time.Second}}
	want = []time.Duration{time.Second, 4 * time.Second, time.Second, 2 * time.Second}
	if got := shortCopyOpening(points, nil, 4*time.Second, 4); !slices.Equal(got, want) {
		t.Fatalf("mixed GOP opening cuts = %v, want %v", got, want)
	}
}
