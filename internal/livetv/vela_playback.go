package livetv

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

func velaDirectLivePlayback(ctx context.Context, tuneID string, channel Channel) *core.VelaLivePlayback {
	identity, ok := core.ObservedVelaLivePlayback(ctx)
	if !ok || core.LiveApp(ctx) != "vela" || identity.DeviceID == "" {
		return nil
	}
	if identity.SessionID == "" {
		identity.SessionID = tuneID
	}
	return &core.VelaLivePlayback{
		SessionID: identity.SessionID,
		DeviceID:  identity.DeviceID,
		Channel:   &core.LiveChannel{ID: channel.ID, Name: channel.Name, Number: channel.Number},
	}
}

// acceptVelaLivePlayback updates the last accepted timeline without changing
// the tuner lease or watch accounting. The caller holds ss.mu.
func (s *Service) acceptVelaLivePlayback(ctx context.Context, ss *session) bool {
	observation, ok := core.ObservedVelaLivePlayback(ctx)
	if !ok || ss.caps.Protocol != "vela" {
		return false
	}
	switch observation.State {
	case "playing", "paused", "buffering":
	default:
		return false
	}
	accepted := core.VelaLivePlayback{State: observation.State, Position: observation.Position, Sequence: observation.Sequence, LastAction: s.clockNow()}
	if last := ss.velaLive; last != nil {
		if observation.Sequence != 0 && observation.Sequence <= last.Sequence {
			return false
		}
		accepted.SessionID, accepted.DeviceID, accepted.Channel = last.SessionID, last.DeviceID, last.Channel
		accepted.Sequence = max(last.Sequence, observation.Sequence)
		if !core.ViewerReportIsAction(last.State, last.State != "", last.Position, observation.State, observation.Position, false) {
			accepted.LastAction = last.LastAction
		}
	}
	ss.velaLive = &accepted
	return true
}

// The playback broker publishes events for ordinary tunes. A direct Vela
// tune owns its events here, on the node that owns the tune, including after
// the frontend that opened it goes away.
func (s *Service) emitDirectVelaPlayback(ctx context.Context, ss *session, kind string, observation *core.VelaLivePlayback) {
	if s.o.VelaPlaybackEvent == nil {
		return
	}
	ss.velaEventMu.Lock()
	defer ss.velaEventMu.Unlock()
	ss.mu.Lock()
	identity := ss.velaLive
	if (observation != nil && observation != identity) || identity == nil || identity.SessionID == "" || !ss.ready ||
		(ss.closed != (kind == "SessionStopped")) || (kind == "SessionStopped" && ss.velaReplaced) {
		ss.mu.Unlock()
		return
	}
	row := s.sessionSnapshotLocked(ss, s.clockNow())
	ss.mu.Unlock()
	s.o.VelaPlaybackEvent(ctx, kind, &row)
}
