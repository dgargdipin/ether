package livetv

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestVelaPlaybackDirectRetuneKeepsIdentityAndOrdersEvents(t *testing.T) {
	ctx := core.WithLiveApp(t.Context(), "vela")
	now := time.Now()
	var events []string
	s := &Service{o: Options{
		Now: func() time.Time { return now },
		VelaPlaybackEvent: func(_ context.Context, kind string, row *core.PlaySession) {
			if row.VelaLive.SessionID != "archive" || row.VelaLive.DeviceID != "tv" || row.UserID != 7 {
				t.Fatalf("incorrect direct Vela identity: %+v", row)
			}
			events = append(events, kind+"/"+row.ID)
		},
	}, sessions: make(map[string]*session)}
	user := &core.User{ID: 7}
	channel := Channel{ID: "news"}
	makeTune := func(id, publicID string) *session {
		identity := core.WithVelaLivePlayback(ctx, core.VelaLivePlayback{SessionID: publicID, DeviceID: "tv"})
		return &session{
			view: core.PlaySession{ID: id, UserID: user.ID}, caps: core.ClientCaps{Protocol: "vela"},
			info:     SessionInfo{ID: id, UserID: user.ID, Channel: channel, StartedAt: now},
			velaLive: velaDirectLivePlayback(identity, id, channel), ephemeral: true,
		}
	}
	commit := func(tune *session, previous map[string]bool) {
		t.Helper()
		s.sessions[tune.info.ID] = tune
		tx := &deviceSwitch{s: s, id: tune.info.ID, previous: previous}
		if err := tx.commit(ctx, tune, nil); err != nil {
			t.Fatal(err)
		}
	}
	report := func(id, state string, sequence uint64, position time.Duration) {
		t.Helper()
		observed := core.WithVelaLivePlayback(ctx, core.VelaLivePlayback{State: state, Sequence: sequence, Position: position})
		if err := s.TouchLiveSession(observed, user, id); err != nil {
			t.Fatal(err)
		}
	}
	old := makeTune("archive", "")
	commit(old, nil)
	report("archive", "playing", 10, time.Minute)
	next := makeTune("at-live", "archive")
	commit(next, map[string]bool{"archive": true})
	report("at-live", "paused", 11, 9*time.Second)
	report("at-live", "playing", 10, time.Minute)
	if next.velaLive.State != "paused" || next.velaLive.Position != 9*time.Second || next.view.ViewerState != "" {
		t.Fatalf("stale telemetry changed state or accounting: %+v", next.velaLive)
	}
	delete(s.sessions, "at-live")
	next.close(s)
	next.close(s)
	want := []string{"SessionStarted/archive", "SessionUpdated/archive", "SessionStarted/at-live", "SessionUpdated/at-live", "SessionStopped/at-live"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("got events %v, want %v", events, want)
	}
}
