package calendar

import (
	"context"
	"crypto/rand"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
)

// Run keeps followed shows' current seasons mirrored, and TMDB's upcoming
// movies, until ctx ends. Run it on one node (the cluster leader).
func (s *Service) Run(ctx context.Context) {
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	var upcomingAt time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if s.o.UpcomingMovies != nil && s.o.Now().Sub(upcomingAt) >= upcomingEvery {
			if err := s.o.UpcomingMovies(ctx); err != nil {
				s.o.Logger.Debug("calendar: upcoming movies", "err", err)
			} else {
				upcomingAt = s.o.Now()
			}
		}
		s.Refresh(ctx)
		timer.Reset(refreshEvery)
	}
}

type refreshStatusStore interface {
	CalendarRefreshStatus(context.Context) (catalog.CalendarRefreshStatus, error)
	SaveCalendarRefreshStatus(context.Context, catalog.CalendarRefreshStatus) error
}

// Refresh checks the followed shows due for a mirror update and publishes the
// result. The activity order keeps most of the budget for recently seen shows.
func (s *Service) Refresh(ctx context.Context) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if ctx.Err() != nil {
		return
	}

	attempt := s.o.Now().UTC()
	outcome := "ok"
	shows, err := s.followedShows(ctx)
	if err != nil {
		s.o.Logger.Warn("calendar: followed shows", "err", err)
		outcome = "failed"
	} else {
		shows = s.refreshBatch(shows)
		successes := 0
		for _, k := range shows {
			if ctx.Err() != nil {
				s.Invalidate()
				return
			}
			s.lastAttempts[k] = attempt
			if err := s.o.Catalog.RefreshSchedule(ctx, k); err != nil {
				s.failedShows[k] = true
				s.o.Logger.Debug("calendar: refresh show", "show", k, "err", err)
			} else {
				delete(s.failedShows, k)
				successes++
			}
		}
		switch {
		case len(shows) > 0 && successes == 0:
			outcome = "failed"
		case len(s.failedShows) > 0:
			outcome = "partial"
		}
	}
	if ctx.Err() != nil {
		s.Invalidate()
		return
	}
	s.publishRefresh(ctx, attempt, outcome)
}

func (s *Service) refreshBatch(shows []core.RatingKey) []core.RatingKey {
	followed := make(map[core.RatingKey]bool, len(shows))
	for _, k := range shows {
		followed[k] = true
	}
	for k := range s.lastAttempts {
		if !followed[k] {
			delete(s.lastAttempts, k)
			delete(s.failedShows, k)
		}
	}
	if len(shows) <= refreshBudget {
		return shows
	}

	oldest := slices.Clone(shows)
	slices.SortStableFunc(oldest, func(a, b core.RatingKey) int {
		return s.lastAttempts[a].Compare(s.lastAttempts[b])
	})
	batch := make([]core.RatingKey, 0, refreshBudget)
	selected := make(map[core.RatingKey]bool, refreshBudget)
	for _, k := range oldest[:refreshBudget/4] {
		batch = append(batch, k)
		selected[k] = true
	}
	for _, k := range shows {
		if !selected[k] {
			batch = append(batch, k)
			if len(batch) == refreshBudget {
				break
			}
		}
	}
	return batch
}

func (s *Service) publishRefresh(ctx context.Context, attempt time.Time, outcome string) {
	s.mu.Lock()
	previous := s.mirror.LastSuccess
	s.mu.Unlock()

	status := catalog.CalendarRefreshStatus{
		Generation: rand.Text(), LastAttempt: attempt, LastSuccess: previous, Outcome: outcome,
	}
	store, shared := s.o.Catalog.(refreshStatusStore)
	if shared {
		persisted, err := store.CalendarRefreshStatus(ctx)
		if err != nil {
			s.o.Logger.Warn("calendar: read previous mirror status", "err", err)
		} else if persisted.LastSuccess.After(status.LastSuccess) {
			status.LastSuccess = persisted.LastSuccess
		}
	}
	if outcome == "ok" {
		status.LastSuccess = s.o.Now().UTC()
	}
	if shared {
		if err := store.SaveCalendarRefreshStatus(ctx, status); err != nil {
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

// followedShows lists every viewer's followed shows, watched ones by most
// recent activity, then watchlisted ones.
func (s *Service) followedShows(ctx context.Context) ([]core.RatingKey, error) {
	acts, err := s.o.Followed(ctx, s.o.Now().Add(-followWindow))
	if err != nil {
		return nil, err
	}
	seen := map[core.RatingKey]bool{}
	var out []core.RatingKey
	for _, a := range acts {
		if !seen[a.Show] {
			seen[a.Show] = true
			out = append(out, a.Show)
		}
	}
	if s.o.Watchlisted != nil {
		lists, err := s.o.Watchlisted(ctx)
		if err != nil {
			return nil, err
		}
		start := len(out)
		for _, keys := range lists {
			for _, k := range keys {
				if k.Kind() == core.KindShow && !seen[k] {
					seen[k] = true
					out = append(out, k)
				}
			}
		}
		slices.Sort(out[start:])
	}
	return out, nil
}
