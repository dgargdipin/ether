package sessions

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type startupTimelinePlayback struct {
	*fakePlayback
	progress func(string, time.Duration, string, bool, bool)
}

func (p startupTimelinePlayback) PlexSessionProgress(id string, position time.Duration, state string, userAction, rejectStartProgress bool) {
	p.progress(id, position, state, userAction, rejectStartProgress)
}

func TestPlexTimelineEffectsKeepRejectedPlayheadOutOfStartupEstimate(t *testing.T) {
	const resume = 125 * time.Second
	s := &brokerSession{public: frontend.Session{ID: "plex-session", Protocol: "plex"}, playID: "source-session"}
	for _, tc := range []struct {
		name          string
		suppressWatch bool
	}{
		{name: "accepted"},
		{name: "rejected", suppressWatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			playback := startupTimelinePlayback{fakePlayback: &fakePlayback{}, progress: func(id string, position time.Duration, state string, userAction, rejectStartProgress bool) {
				calls++
				if id != s.playID || position != resume+9*time.Second || state != "playing" || userAction || rejectStartProgress != tc.suppressWatch {
					t.Errorf("progress = (%q, %v, %q, %t, %t), want bound source, resumed playhead, playing and rejection %t", id, position, state, userAction, rejectStartProgress, tc.suppressWatch)
				}
			}}
			b := &Broker{deps: BrokerDeps{Playback: playback, Events: &EventBus{}}}
			b.applyTimelineEffects(t.Context(), s, &core.Viewer{ID: 1}, frontend.Timeline{
				Position: resume + 9*time.Second, State: "playing", SuppressWatch: tc.suppressWatch,
			})
			if calls != 1 {
				t.Fatalf("forwarded %d progress reports, want one", calls)
			}
		})
	}
}
