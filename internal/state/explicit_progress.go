package state

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *State) explicitProgressChange(ctx context.Context, user int64, key core.RatingKey, w progressWrite) rowChange {
	return func(cur *row, now time.Time) (bool, bool, []Event) {
		if !w.at.IsZero() && watchWriteStale(ctx, now, cur.watchAt) {
			cur.skipSave = true
			return false, false, nil
		}
		before := cur.ws.ViewOffset
		complete := reduceWatchAction(cur, w, now, s.ResumeAfter()).completed
		ev := Event{Kind: EventProgress, UserID: user, Key: key, Offset: w.offset, HasOffset: !w.origin.TimelinePositionOmitted, Duration: cur.ws.Duration, Completed: complete, Offline: w.state == "explicit-offline-complete" || w.state == "explicit-offline-clear", State: w.timelineState, At: now}
		if complete {
			ev.Fraction = 1
			completion := ev
			completion.Kind = EventCompleted
			if ev.State != "" {
				// Close live playback while keeping the completed watch as
				// the sole event that describes the persisted change.
				ev.Kind = EventPlayback
				return key.Kind() != core.KindPlaylist, true, []Event{ev, completion}
			}
			return key.Kind() != core.KindPlaylist, true, []Event{completion}
		}
		if ev.Duration > 0 {
			ev.Fraction = min(float64(ev.Offset)/float64(ev.Duration), 1)
		}
		ev.ResumeSet, ev.Resume = !w.skipResume && cur.ws.ViewOffset != before, cur.ws.ViewOffset
		return false, false, []Event{ev}
	}
}

// ApplyWatchMutation persists a decision already made by the caller's policy.
func (s *State) ApplyWatchMutation(ctx context.Context, user int64, key core.RatingKey, m frontend.WatchMutation) error {
	switch m.Kind {
	case "begin", "resume", "complete", "clear", "offline-complete", "offline-clear":
	default:
		return core.ErrNotAvailable
	}
	accepted, err := s.submitProgress(frontend.WithTimelineStatus(ctx, m.ReportedState), user, key, m.Offset, m.Duration, "explicit-"+m.Kind)
	if m.Rejected != nil {
		*m.Rejected = !accepted && err == nil
	}
	return err
}

// ObservePlayback publishes a live report without writing resume or history.
func (s *State) ObservePlayback(ctx context.Context, user int64, key core.RatingKey, offset, duration time.Duration, status string) {
	if duration <= 0 || (key.Kind() != core.KindMovie && key.Kind() != core.KindEpisode) {
		return
	}
	switch status {
	case "playing", "buffering", "paused", "stopped":
		offset = min(max(offset, 0), duration)
		origin := originFrom(ctx)
		s.emit(Event{Kind: EventPlayback, UserID: user, Key: key, Offset: offset, HasOffset: !origin.TimelinePositionOmitted, Duration: duration,
			Fraction: float64(offset) / float64(duration), State: status, At: s.now().UTC(), Origin: origin})
	}
}
