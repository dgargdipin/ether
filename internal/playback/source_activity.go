package playback

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SourcePlaybackProgress applies trusted remote activity to one exact source.
// Unlike frontend timeline matching, it cannot refresh another surface or a
// replacement generation belonging to the same viewer/device/title.
func (m *Manager) SourcePlaybackProgress(ctx context.Context, id, revision string, viewer int64, client string, key core.RatingKey, position time.Duration, state string) error {
	if position < 0 || (state != "playing" && state != "paused") || revision == "" {
		return core.ErrSourceChanged
	}
	s := m.lookup(id)
	if s == nil {
		return core.ErrSourceChanged
	}
	if err := lockUnlessFailingOver(ctx, s); err != nil {
		return err
	}
	defer unlock(s.failSem)
	ps := s.snapshot(m.now())
	if ps.UserID != viewer || ps.ClientID != client || ps.Key != key || core.SourceRevision(ps) != revision {
		return core.ErrSourceChanged
	}
	now := m.now()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return core.ErrSourceChanged
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	prevState := s.viewerState
	prevPausedAt := s.pausedAt
	prevPos := s.viewerPosition
	prevProgressAt := s.lastProgressAt
	hasPrevPos := !s.viewerAt.IsZero()
	firstPos := !hasPrevPos || s.viewerState != state
	acted := core.ViewerReportIsAction(prevState, hasPrevPos, prevPos, state, position, false)
	redirectGen := m.confirmRedirect(s, position, state, now)
	if !s.caps.NoPlaybackTelemetry {
		s.observeRedirectPictureLocked(now)
		s.exp.earlyPlaying = s.caps.Protocol == "plex"
		s.exp.observe(now, !s.caps.InferBuffering && s.caps.Protocol != "jellyfin", position, state)
	}
	s.observeViewing(now, position, state, true)
	s.viewerPosition = position
	s.viewerAt = now
	s.lastProgressAt = now
	if acted {
		s.lastActionAt = now
		s.awayReleased = false
	}
	s.setViewerStateLocked(state, now)
	if state == "paused" || state == "stopped" {
		s.invalidateDirectRetryLocked()
	}
	s.lastActive = now
	s.stopAt = time.Time{}
	var pausedRelease string
	if state == "paused" && s.cur != nil {
		pausedRelease = s.cur.releaseID()
	}
	reserve := s.reserveRequestLocked(position, state)
	s.mu.Unlock()
	if redirectGen != nil {
		m.recordDeliveredRelease(ctx, s, redirectGen)
	}
	if prevState == "playing" && state == "playing" && position > prevPos {
		m.queueVideoLoudness(s, prevPos, position)
	}
	m.observeProgressDomainEvents(s, prevState, prevPausedAt, prevPos, prevProgressAt, state, position, now)
	m.noteTimelineStall(s, now)
	if firstPos {
		m.emitEvent("progress", s, nil)
	}
	m.startSubtitleCheck(s)
	m.noteCause(pausedRelease, core.CacheCausePaused)
	m.maintainReserve(s, reserve)
	return nil
}
