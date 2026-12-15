package livetv

import (
	"time"
)

// archiveProgress credits position changes between reports from one archive
// session. The first position, seeks and pauses never add viewing time.
type archiveProgress struct {
	at               time.Time
	position         time.Duration
	playing          bool
	watched, reached time.Duration
}

func (p *archiveProgress) observe(at time.Time, position time.Duration, status string) {
	if !at.After(p.at) {
		return
	}
	delta, elapsed := position-p.position, at.Sub(p.at)
	if p.playing && status != "buffering" && elapsed <= 2*time.Minute && delta > 0 && delta <= elapsed+2*time.Second {
		p.watched += min(delta, elapsed)
		p.reached = max(p.reached, position)
	}
	p.at, p.position, p.playing = at, position, status == "playing"
}

// Reports without a session ID (including Plex timelines) can establish
// progress only when exactly one active archive matches the viewer and airing.
func (s *Service) observeArchiveProgress(id string, airing catchUpAiring, at time.Time, position time.Duration, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id != "" {
		if ss := s.sessions[id]; ss != nil {
			ss.observeArchiveProgress(airing, at, position, status)
		}
		return
	}
	var match *session
	for _, ss := range s.sessions {
		ss.mu.Lock()
		ok := ss.matchesArchiveProgress(airing)
		ss.mu.Unlock()
		if ok {
			if match != nil {
				return
			}
			match = ss
		}
	}
	if match != nil {
		match.observeArchiveProgress(airing, at, position, status)
	}
}

func (ss *session) matchesArchiveProgress(airing catchUpAiring) bool {
	return !ss.closed && ss.info.UserID == airing.user && ss.catchUp != nil &&
		ss.catchUp.info.ProgrammeID == airing.programme && !ss.catchUp.info.StartOver
}

func (ss *session) observeArchiveProgress(airing catchUpAiring, at time.Time, position time.Duration, status string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.matchesArchiveProgress(airing) {
		ss.archiveProgress.observe(at, position, status)
	}
}
