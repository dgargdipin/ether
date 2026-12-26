package playback

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Viewing time is how long the viewer watched this session, measured from
// the viewer's own timeline reports for it. History shows it as the play's
// viewing time and completion, so neither depends on matching watch-state
// events back to a play by viewer and title alone.
const (
	// viewingSeekSlack tolerates position jitter between two reports
	// before the advance reads as a seek rather than playback.
	viewingSeekSlack = 2 * time.Second
	// viewingMaxGap bounds the silence between reports that can
	// establish continuous playback.
	viewingMaxGap = 2 * time.Minute
)

type viewingClock struct {
	from    time.Time     // the previous report, while playing; zero otherwise
	pos     time.Duration // its position
	watched time.Duration
	reached time.Duration // furthest position reported while playing
	pending time.Duration // a small startup advance awaiting further motion
}

type outputViewingClock struct {
	viewingClock
	confirmedAt time.Time
}

func (v *outputViewingClock) observe(now time.Time, pos time.Duration, state string, credit bool) {
	v.viewingClock.observe(now, pos, state, credit)
	if v.confirmedAt.IsZero() && v.watched >= core.StartupSuccessProgress {
		v.confirmedAt = now
	}
}

// observeViewing keeps a playhead baseline while a player is trying to
// start. Once its timeline confirms motion, the interval that showed the
// first picture can count toward History.
func (s *session) observeViewing(now time.Time, pos time.Duration, state string, credit bool) {
	if (!s.caps.NoPlaybackTelemetry || s.adapterReported) && s.exp.pictureAt.IsZero() {
		s.viewing.observe(now, pos, state, false)
		s.outputViewing.observe(now, pos, state, false)
		s.viewing.reached = 0
		return
	}
	s.viewing.observe(now, pos, state, credit)
	s.outputViewing.observe(now, pos, state, credit)
}

// observe accounts one viewer report. The interval since the previous
// report counts the confirmed playhead advance while playing. The credit
// flag assigns that interval to one session when a report matches several.
func (v *viewingClock) observe(now time.Time, pos time.Duration, state string, credit bool) {
	if credit && !v.from.IsZero() {
		dt, dp := now.Sub(v.from), pos-v.pos
		switch {
		case dt <= 0 || dt > viewingMaxGap || dp < 0 || dp > dt+viewingSeekSlack:
			v.pending = 0
		case dp > 0:
			if v.watched == 0 && v.pending == 0 && dp <= viewingSeekSlack {
				// A player may report the first segment boundary just before
				// giving up. Wait for another playing report with motion.
				v.pending = min(dp, dt)
			} else if v.pending == 0 || state == "playing" {
				v.watched += v.pending + min(dp, dt)
				v.pending = 0
			}
		}
	}
	if !credit || state != "playing" {
		v.pending = 0
	}
	if state != "playing" {
		v.from = time.Time{}
		return
	}
	v.from, v.pos = now, pos
	if v.pending == 0 {
		v.reached = max(v.reached, pos)
	}
}

// viewingSession picks the session a viewer report's interval is credited
// to among the sessions it matched: the newest one serving media, else the
// newest preparation.
func viewingSession(sessions []*session) *session {
	var best *session
	var bestCandidate *core.SessionCandidate
	selection := core.SessionSelection{Purpose: core.ItemProgressSession}
	for _, s := range sessions {
		s.mu.Lock()
		candidate := core.SessionCandidate{ID: s.id, Opened: !s.preparedOnly, StartedAt: s.startedAt}
		closed := s.closed
		s.mu.Unlock()
		if !closed && selection.Prefers(candidate, bestCandidate) {
			best, bestCandidate = s, &candidate
		}
	}
	return best
}
