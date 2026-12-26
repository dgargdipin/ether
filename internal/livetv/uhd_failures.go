package livetv

import (
	"sync"
	"time"
)

const (
	uhdFailuresWithin = 10 * time.Minute // a second failure this soon is more than bad luck
	uhdPause          = time.Hour
)

// uhdFailures decides when 4K channels are held back. One stopped encoder costs
// only its own channel. If a channel started after that fails too, soon after,
// every new channel starts at 1080p for a while. Channels that ran side by side
// and stopped together count as one failure.
type uhdFailures struct {
	mu    sync.Mutex
	last  time.Time
	until time.Time
	works bool // the owner's notice, if any, was withdrawn since the last pause
}

func (f *uhdFailures) paused(now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return now.Before(f.until)
}

// failed records that a 4K channel started at started has failed, and reports
// whether that begins a pause.
func (f *uhdFailures) failed(started, now time.Time) (until time.Time, pause bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	recent := !f.last.IsZero() && now.Sub(f.last) < uhdFailuresWithin
	if now.Before(f.until) || recent && !started.After(f.last) {
		return f.until, false
	}
	if !recent {
		f.last = now
		return f.until, false
	}
	f.last, f.until, f.works = time.Time{}, now.Add(uhdPause), false
	return f.until, true
}

// noteUHDPicture is called when a 4K channel has made its first piece. The first
// one after a pause, or after a restart, withdraws the owner's notice.
func (s *Service) noteUHDPicture() {
	f := &s.uhdFailures
	f.mu.Lock()
	first := !f.works && !time.Now().Before(f.until)
	f.works = f.works || first
	f.mu.Unlock()
	if first && s.o.UHDWorks != nil {
		go s.o.UHDWorks()
	}
}

func (s *Service) noteUHDFailure(started time.Time) {
	now := time.Now()
	until, pause := s.uhdFailures.failed(started, now)
	if !pause {
		return
	}
	s.o.Logger.Warn("4K channels are held at 1080p after repeated failures", "until", until)
	if s.o.UHDPaused != nil {
		go s.o.UHDPaused(until) // never on the way to a picture
	}
}
