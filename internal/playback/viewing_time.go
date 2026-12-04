package playback

import "time"

// Viewing time is how long the viewer watched this session, measured from
// the viewer's own timeline reports for it. History shows it as the play's
// viewing time and completion, so neither depends on matching watch-state
// events back to a play by viewer and title alone.
const (
	// viewingSeekSlack tolerates position jitter between two reports
	// before the advance reads as a seek rather than playback.
	viewingSeekSlack = 2 * time.Second
	// viewingMaxGap bounds the wall-clock credit for an interval whose
	// position jumped (a seek or a restart): a longer silence is a missing
	// client, not viewing.
	viewingMaxGap = 2 * time.Minute
)

type viewingClock struct {
	from    time.Time     // the previous report, while playing; zero otherwise
	pos     time.Duration // its position
	watched time.Duration
	reached time.Duration // furthest position reported while playing
}

// observe accounts one viewer report. The interval since the previous
// report counts only if that report was "playing": the position the player
// advanced over it, or, after a seek, the wall-clock time between the two
// reports. credit is false for a session that shares the viewer's reports
// with the session the viewer is watching, so one interval counts once.
func (v *viewingClock) observe(now time.Time, pos time.Duration, state string, credit bool) {
	if credit && !v.from.IsZero() {
		dt, dp := now.Sub(v.from), pos-v.pos
		switch {
		case dt <= 0:
		case dp >= 0 && dp <= dt+viewingSeekSlack:
			v.watched += min(dp, dt)
		case dt <= viewingMaxGap:
			v.watched += dt
		}
	}
	if state != "playing" {
		v.from = time.Time{}
		return
	}
	v.from, v.pos = now, pos
	v.reached = max(v.reached, pos)
}

// viewingSession picks the session a viewer report's interval is credited
// to among the sessions it matched: the newest one serving media, else the
// newest preparation.
func viewingSession(sessions []*session) *session {
	var best *session
	var bestStarted time.Time
	bestPrepared := false
	for _, s := range sessions {
		s.mu.Lock()
		prepared, started, closed := s.preparedOnly, s.startedAt, s.closed
		s.mu.Unlock()
		if closed {
			continue
		}
		if best == nil || (bestPrepared && !prepared) || (prepared == bestPrepared && started.After(bestStarted)) {
			best, bestStarted, bestPrepared = s, started, prepared
		}
	}
	return best
}
