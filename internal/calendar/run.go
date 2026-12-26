package calendar

import (
	"context"
	"crypto/rand"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/store"
)

// Run keeps followed shows' current seasons mirrored, and TMDB's upcoming
// movies, until ctx ends. Run it on one node (the cluster leader).
//
// It sleeps until the earliest calendar_follow check falls due, or until
// something wakes it (Wake, WakeUpcoming, SourcesChanged, here or on another
// node). With nothing due and no wake it runs no statement.
func (s *Service) Run(ctx context.Context) {
	if s.o.DB == nil {
		return
	}
	f := follows{s.o.DB}
	wake := make(chan struct{}, 1)
	s.wakeMu.Lock()
	s.wake = wake
	s.wants = wants{}
	s.wakeMu.Unlock()
	defer func() {
		s.wakeMu.Lock()
		s.wake = nil
		s.wakeMu.Unlock()
	}()
	var read time.Time // when the schedule was last read
	for {
		w := s.takeWants()
		if w.sources {
			if err := f.wakeWaiting(ctx); err != nil && ctx.Err() == nil {
				s.o.Logger.Warn("calendar: wake parked shows", "err", err)
			}
		}
		if w.upcoming {
			s.refreshUpcoming(ctx)
		}
		read = s.o.Now()
		next, scheduled, err := f.nextCheck(ctx, read)
		if ctx.Err() != nil {
			return
		}
		var delay time.Duration
		switch {
		case err != nil:
			s.o.Logger.Warn("calendar: read schedule", "err", err)
			delay, scheduled = followRetry, true
		case scheduled && !next.After(read):
			if progressed, _ := s.refreshDue(ctx, f); progressed {
				continue
			}
			// Nothing could be checked (a database error): try later.
			delay = followRetry
		case scheduled:
			delay = next.Sub(read)
		}
		var timer <-chan time.Time
		var stop func() bool
		if scheduled {
			t := time.NewTimer(delay)
			timer, stop = t.C, t.Stop
		}
		select {
		case <-ctx.Done():
			if stop != nil {
				stop()
			}
			return
		case <-timer:
		case <-wake:
			if stop != nil {
				stop()
			}
			// Wakes while viewers are active reread the schedule at most
			// once per wakeSpacing.
			if wait := read.Add(wakeSpacing).Sub(s.o.Now()); wait > 0 && (!scheduled || wait < delay) {
				t := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
		}
	}
}

func (s *Service) takeWants() wants {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	w := s.wants
	s.wants = wants{}
	return w
}

// Wake tells Run a show may have been followed: a watch or a watchlist
// change was saved here. The database already holds the follow; this only
// saves Run waiting for its next scheduled check.
func (s *Service) Wake() { s.signal(wants{schedule: true}) }

// WakeUpcoming is a calendar being opened: Run mirrors any newly followed
// show and TMDB's upcoming movies if they are stale.
func (s *Service) WakeUpcoming() { s.signal(wants{schedule: true, upcoming: true}) }

// SourcesChanged makes shows parked for want of a metadata source due again.
func (s *Service) SourcesChanged() { s.signal(wants{schedule: true, sources: true}) }

const (
	hintSchedule = "schedule"
	hintUpcoming = "upcoming"
	hintSources  = "sources"
)

// signal records w for Run here and passes it to the other nodes (one
// message per wakeSpacing; a held one is sent at the end of the spacing).
// It never touches the database, so a request may call it.
func (s *Service) signal(w wants) {
	s.wakeMu.Lock()
	s.wants.schedule = s.wants.schedule || w.schedule
	s.wants.upcoming = s.wants.upcoming || w.upcoming
	s.wants.sources = s.wants.sources || w.sources
	if s.wake != nil {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	iv := s.inval
	send := false
	if iv != nil && !s.sendLater {
		if wait := time.Until(s.sent.Add(wakeSpacing)); wait > 0 {
			s.sendLater = true
			time.AfterFunc(wait, s.sendHeld)
		} else {
			s.sent, send = time.Now(), true
		}
	}
	s.wakeMu.Unlock()
	if send {
		go iv.Notify(hintsFor(w))
	}
}

// sendHeld sends the wakes held back by wakeSpacing.
func (s *Service) sendHeld() {
	s.wakeMu.Lock()
	iv := s.inval
	s.sendLater, s.sent = false, time.Now()
	s.wakeMu.Unlock()
	// The held wakes are not tracked one by one: ask for everything.
	iv.Notify(hintSchedule + "," + hintUpcoming + "," + hintSources)
}

func hintsFor(w wants) string {
	hint := hintSchedule
	if w.upcoming {
		hint += "," + hintUpcoming
	}
	if w.sources {
		hint += "," + hintSources
	}
	return hint
}

// SetBus connects the cluster bus, so a wake on any node reaches the leader
// (nil disconnects). A standalone server never calls it.
func (s *Service) SetBus(bus clusterbus.Bus) {
	if s == nil {
		return
	}
	iv := clusterbus.NewInvalidator(bus, "calendar", s.o.Logger, s.applyRemote)
	s.wakeMu.Lock()
	old := s.inval
	s.inval = iv
	s.wakeMu.Unlock()
	old.Close()
}

func (s *Service) applyRemote(_ context.Context, hints []string, all bool) {
	w := wants{schedule: true, upcoming: all, sources: all}
	for _, h := range hints {
		for _, part := range splitHint(h) {
			switch part {
			case hintUpcoming:
				w.upcoming = true
			case hintSources:
				w.sources = true
			}
		}
	}
	// Recorded for Run only: a remote wake is not sent on again.
	s.wakeMu.Lock()
	s.wants.schedule = true
	s.wants.upcoming = s.wants.upcoming || w.upcoming
	s.wants.sources = s.wants.sources || w.sources
	if s.wake != nil {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	s.wakeMu.Unlock()
	// Another node's state changed the mirror's followers: drop cached
	// calendars too.
	s.Invalidate()
}

func splitHint(h string) []string {
	var out []string
	for len(h) > 0 {
		i := 0
		for i < len(h) && h[i] != ',' {
			i++
		}
		out = append(out, h[:i])
		if i == len(h) {
			break
		}
		h = h[i+1:]
	}
	return out
}

func (s *Service) refreshUpcoming(ctx context.Context) {
	if s.o.UpcomingMovies == nil {
		return
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if !s.upcomingAt.IsZero() && s.o.Now().Sub(s.upcomingAt) < upcomingEvery {
		return
	}
	if err := s.o.UpcomingMovies(ctx); err != nil {
		s.o.Logger.Debug("calendar: upcoming movies", "err", err)
		return
	}
	s.upcomingAt = s.o.Now()
}

type refreshStatusStore interface {
	CalendarRefreshStatus(context.Context) (catalog.CalendarRefreshStatus, error)
	SaveCalendarRefreshStatus(context.Context, catalog.CalendarRefreshStatus) error
}

// Refresh checks every followed show that is due now (tests and tools; the
// server's Run does this as shows fall due).
func (s *Service) Refresh(ctx context.Context) {
	if s.o.DB == nil {
		return
	}
	for {
		if _, more := s.refreshDue(ctx, follows{s.o.DB}); !more {
			return
		}
	}
}

// refreshDue checks up to refreshBudget due shows and publishes the result.
// A show nobody follows any more leaves the schedule; the rest are
// rescheduled for when their mirror next goes stale. progressed is whether
// any due show was rescheduled or dropped; more is whether a further turn
// may find more due.
func (s *Service) refreshDue(ctx context.Context, f follows) (progressed, more bool) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	attempt := s.o.Now().UTC()
	shows, err := f.due(ctx, attempt, refreshBudget)
	if err != nil {
		if ctx.Err() == nil {
			s.o.Logger.Warn("calendar: due shows", "err", err)
		}
		return false, false
	}
	if len(shows) == 0 {
		return false, false
	}
	generation, tracked := s.catalogueGeneration()
	since := attempt.Add(-followWindow)
	checked, successes, done := 0, 0, 0
	for _, k := range shows {
		if ctx.Err() != nil {
			s.Invalidate()
			return done > 0, false
		}
		followed, err := f.stillFollowed(ctx, k, since)
		if err != nil {
			s.o.Logger.Warn("calendar: check follow", "show", k, "err", err)
			continue
		}
		if !followed {
			delete(s.failedShows, k)
			if err := f.drop(ctx, k, since); err != nil {
				s.o.Logger.Warn("calendar: drop unfollowed show", "show", k, "err", err)
				continue
			}
			done++
			continue
		}
		checked++
		next, err := s.o.Catalog.RefreshSchedule(ctx, k)
		if err != nil {
			if ctx.Err() != nil {
				s.Invalidate()
				return done > 0, false
			}
			s.failedShows[k] = true
			s.o.Logger.Debug("calendar: refresh show", "show", k, "err", err)
			next = s.o.Now().Add(followRetry)
		} else {
			delete(s.failedShows, k)
			successes++
		}
		at := int64(waitingCheck)
		if !next.IsZero() {
			// Never due again within the minute, whatever next says.
			at = max(next.Unix(), s.o.Now().Add(wakeSpacing).Unix())
		}
		if err := f.schedule(ctx, k, at); err != nil {
			s.o.Logger.Warn("calendar: schedule show", "show", k, "err", err)
			continue
		}
		done++
	}
	outcome := "ok"
	switch {
	case checked > 0 && successes == 0:
		outcome = "failed"
	case len(s.failedShows) > 0:
		outcome = "partial"
	}
	if checked > 0 {
		after, _ := s.catalogueGeneration()
		s.publishRefresh(ctx, attempt, outcome, !tracked || after != generation)
	}
	return done > 0, done > 0 && len(shows) == refreshBudget
}

// catalogueGeneration is the catalogue's write generation, when the catalogue
// reports one: a pass that leaves it unchanged changed nothing it mirrors.
func (s *Service) catalogueGeneration() (uint64, bool) {
	c, ok := s.o.Catalog.(interface{ WriteGeneration() uint64 })
	if !ok {
		return 0, false
	}
	return c.WriteGeneration(), true
}

// publishRefresh publishes a pass's outcome. A pass that changed nothing
// the mirror holds, with the outcome already published, keeps the shared
// status as it is: an idle server does not rewrite it every pass. Only this
// node's copy notes the attempt.
func (s *Service) publishRefresh(ctx context.Context, attempt time.Time, outcome string, changed bool) {
	s.mu.Lock()
	previous := s.mirror.LastSuccess
	s.mu.Unlock()

	status := catalog.CalendarRefreshStatus{
		Generation: rand.Text(), LastAttempt: attempt, LastSuccess: previous, Outcome: outcome,
	}
	statusStore, shared := s.o.Catalog.(refreshStatusStore)
	var persisted catalog.CalendarRefreshStatus
	persistedOK := false
	if shared {
		var err error
		persisted, err = statusStore.CalendarRefreshStatus(ctx)
		if err != nil {
			s.o.Logger.Warn("calendar: read previous mirror status", "err", err)
		} else {
			persistedOK = true
			if persisted.LastSuccess.After(status.LastSuccess) {
				status.LastSuccess = persisted.LastSuccess
			}
		}
	}
	if outcome == "ok" {
		status.LastSuccess = s.o.Now().UTC()
	}
	if shared && persistedOK && !changed && persisted.Generation != "" && persisted.Outcome == outcome &&
		(outcome != "ok" || !persisted.LastSuccess.IsZero()) {
		status.Generation = persisted.Generation
		s.mu.Lock()
		if s.mirror.Generation == "" || s.mirror.Generation == persisted.Generation {
			s.mirror = status
		}
		s.mu.Unlock()
		return
	}
	if shared {
		if err := statusStore.SaveCalendarRefreshStatus(store.MaintenanceWrite(ctx), status); err != nil {
			s.o.Logger.Warn("calendar: save mirror status", "err", err)
			s.Invalidate()
			return
		}
	}

	s.mu.Lock()
	s.mirror = status
	s.invalidateLocked()
	s.mu.Unlock()
}
