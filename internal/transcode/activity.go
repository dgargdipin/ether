package transcode

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ActiveMediaSessions snapshots local encoders with recent client media demand.
// Playlist polls and encoder creation do not update the media clock.
func (m *Manager) ActiveMediaSessions() []*core.PlaySession {
	m.mu.Lock()
	hls := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		hls = append(hls, s)
	}
	progressive := make([]*httpSession, 0, len(m.httpSessions))
	for _, s := range m.httpSessions {
		progressive = append(progressive, s)
	}
	m.mu.Unlock()

	now := m.now()
	out := make([]*core.PlaySession, 0, len(hls)+len(progressive))
	for _, s := range hls {
		activity := s.activitySnapshot(now)
		last := activity.lastMedia
		window := core.PlayingEvidenceWindowHLS
		if s.shortMedia {
			window = core.PlayingEvidenceWindowShort
		}
		if s.resumeChild || activity.stopped || activity.pauseDeadline != 0 ||
			!(recentMedia(last, now, window) || (!last.IsZero() && activity.busy)) {
			continue
		}
		if !s.MediaOwnerAlive() {
			continue
		}
		row := encoderActivity(s.ID(), s.activitySourceID, s.created, last, s.shortMediaActivity)
		if e := s.EncoderStatus(); e != nil {
			row.Encoder, row.Decision = e, e.Decision.Kind
			row.DecisionVideoCopy, row.DecisionAudioCopy = e.Decision.VideoCopy, e.Decision.AudioCopy
		}
		out = append(out, row)
	}
	for _, s := range progressive {
		s.mu.Lock()
		last, req := s.lastMediaAccess, s.req
		s.mu.Unlock()
		window := core.PlayingEvidenceWindowDirect
		if req.ShortMedia {
			window = core.PlayingEvidenceWindowShort
		}
		if !recentMedia(last, now, window) || s.Closed() || !s.MediaOwnerAlive() {
			continue
		}
		row := encoderActivity(s.ID(), req.ActivitySourceID, time.Time{}, last, req.ShortMediaActivity)
		row.Decision = req.Decision.Kind
		row.DecisionVideoCopy, row.DecisionAudioCopy = req.Decision.VideoCopy, req.Decision.AudioCopy
		out = append(out, row)
	}
	return out
}

func (s *Session) MediaOwnerAlive() bool {
	return s.mediaOwnerAlive == nil || s.mediaOwnerAlive()
}

func (s *httpSession) MediaOwnerAlive() bool {
	s.mu.Lock()
	alive := s.req.MediaOwnerAlive
	s.mu.Unlock()
	return alive == nil || alive()
}

func encoderActivity(id, sourceID string, started, last time.Time, clip *core.PlaySession) *core.PlaySession {
	row := &core.PlaySession{}
	if clip != nil {
		*row = *clip
	}
	row.ID = id
	row.ActivitySourceID = sourceID
	row.StartedAt, row.LastActive = started, last
	row.Liveness = core.SessionLivenessPlaying
	return row
}

func recentMedia(last, now time.Time, window time.Duration) bool {
	return !last.IsZero() && now.Sub(last) <= window
}
