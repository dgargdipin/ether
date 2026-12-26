package availability

import (
	"cmp"
	"context"
	"database/sql"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Followed seasons.
//
// Under the playable gate an aired episode stays hidden until Ether sees a
// playable release for it. Release feeds find most of them, but a feed reads
// at most its daily page allowance, so a busy indexer can post an episode
// the feed never reaches. Nothing else looks: viewer reveals reuse cached
// answers only, and nobody opens a show whose new episode is not shown.
//
// A season a viewer opened or played is followed for seasonFollowWindow.
// Each reveal of it stores when its next look is due (next_at): the air time
// of its next hidden episode, or, while an aired one is still hidden, when
// the season's search cooldown or the hourly cap allows the next search,
// until seasonRevisitWindow after that episode aired. The leader arms one
// timer at the earliest next_at and wakes only then or when a reveal moves
// it. A look sends one live season search, charged to each indexer's daily
// background allowance after its reserved head polls, and none at all when
// the feeds have already opened the episode.
const (
	// seasonFollowWindow is how long a season stays followed after a
	// viewer opened or played it.
	seasonFollowWindow = 30 * 24 * time.Hour
	// seasonRevisitWindow is how long after an episode airs a followed
	// season keeps looking for it.
	seasonRevisitWindow = 4 * 24 * time.Hour
	// seasonRevisitBatch bounds the seasons one wake looks at; the next
	// wake follows immediately while more are due.
	seasonRevisitBatch = 16
	// seasonFollowRefresh spaces a viewer's repeated follow writes for a
	// season whose schedule did not change.
	seasonFollowRefresh = time.Hour
)

// IndexerSearch adapts the indexer search for availability. Every search
// reuses cached answers only, except a followed season's look, which its
// background allowance admits request by request.
func IndexerSearch(search func(context.Context, core.SearchRequest) ([]core.Release, error)) func(context.Context, core.SearchRequest) ([]core.Release, error) {
	return func(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
		if !core.AdmittedBackgroundSearch(ctx) {
			ctx = core.WithCachedIndexerSearch(ctx)
		}
		return search(ctx, req)
	}
}

// airedHidden reports an episode that has aired but that the playable gate
// still hides because no release has been verified for it.
func airedHidden(ep core.Title, now time.Time, input discoverySnapshot) bool {
	return ep.Season > 0 && ep.Episode > 0 && ep.IsReleased(now) && input.needsEvidence(ep)
}

// seasonFollowUp collects, during one reveal, what decides the season's
// next look.
type seasonFollowUp struct {
	season core.RatingKey
	mode   revealMode
	at     time.Time
	// searchFrom is the earliest the season may be searched again.
	searchFrom time.Time
	// waiting holds the air time of each episode still hidden for want of
	// a playable release.
	waiting map[core.RatingKey]time.Time
}

func (f *seasonFollowUp) wait(ep core.Title, input discoverySnapshot) {
	aired := cmp.Or(ep.Released, ep.EpisodeAirDate)
	if aired.IsZero() || !input.needsEvidence(ep) {
		// An episode shown on its date needs no look.
		return
	}
	if f.waiting == nil {
		f.waiting = map[core.RatingKey]time.Time{}
	}
	f.waiting[ep.Key] = aired
}

func (f *seasonFollowUp) found(key core.RatingKey) { delete(f.waiting, key) }

// due reports a hidden episode that aired within the revisit window.
func (f *seasonFollowUp) due(key core.RatingKey) bool {
	aired, waiting := f.waiting[key]
	return waiting && !aired.After(f.at) && f.at.Sub(aired) <= seasonRevisitWindow
}

// next is when the season's next look is due, zero when none is.
func (f *seasonFollowUp) next() time.Time {
	var next time.Time
	for _, aired := range f.waiting {
		at := aired
		if f.searchFrom.After(at) {
			at = f.searchFrom
		}
		if at.After(aired.Add(seasonRevisitWindow)) {
			continue
		}
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	return next
}

type revisitWrite struct {
	engaged time.Time
	next    int64
}

// seasonRevisitsReady reports that availability_season_reveal has the
// follow columns, probing again until it does.
func (s *Service) seasonRevisitsReady(ctx context.Context) bool {
	if s.revisitReady.Load() {
		return true
	}
	if !s.hasSeasonRevealTable {
		return false
	}
	rows, err := s.db.QueryContext(ctx, `SELECT engaged_at,next_at FROM availability_season_reveal LIMIT 0`)
	if err != nil {
		return false
	}
	rows.Close()
	s.revisitReady.Store(true)
	return true
}

// scheduleSeasonFollowUp stores the season's next look after a reveal. A
// viewer's reveal also marks the season followed; a scheduled look keeps
// the season's follow time and stops once it has lapsed.
func (s *Service) scheduleSeasonFollowUp(ctx context.Context, f *seasonFollowUp) {
	if ctx.Err() != nil || !s.seasonRevisitsReady(ctx) {
		return
	}
	var nextTS int64
	if next := f.next(); !next.IsZero() {
		nextTS = next.Unix()
	}
	key := int64(f.season)
	if f.mode == revealFollowUp {
		s.revealMu.Lock()
		delete(s.revisitWritten, f.season)
		s.revealMu.Unlock()
		_, _ = s.db.ExecContext(ctx, `UPDATE availability_season_reveal SET next_at=CASE WHEN engaged_at>=? THEN ? ELSE 0 END WHERE season_key=?`,
			nextTS-int64(seasonFollowWindow/time.Second), nextTS, key)
		return
	}
	if nextTS > f.at.Add(seasonFollowWindow).Unix() {
		nextTS = 0
	}
	s.revealMu.Lock()
	if w, ok := s.revisitWritten[f.season]; ok && w.next == nextTS && f.at.Sub(w.engaged) < seasonFollowRefresh {
		s.revealMu.Unlock()
		return
	}
	if s.revisitWritten == nil {
		s.revisitWritten = map[core.RatingKey]revisitWrite{}
	}
	if len(s.revisitWritten) >= 1024 {
		for k, w := range s.revisitWritten {
			if f.at.Sub(w.engaged) >= seasonFollowRefresh {
				delete(s.revisitWritten, k)
			}
		}
	}
	s.revisitWritten[f.season] = revisitWrite{engaged: f.at, next: nextTS}
	s.revealMu.Unlock()
	var err error
	if nextTS > 0 {
		_, err = s.db.ExecContext(ctx, `INSERT INTO availability_season_reveal(season_key,checked_at,engaged_at,next_at) VALUES(?,0,?,?)
 ON CONFLICT(season_key) DO UPDATE SET engaged_at=excluded.engaged_at,next_at=excluded.next_at`, key, f.at.Unix(), nextTS)
	} else {
		// Without a look to schedule, only a season already followed is
		// written: a viewed show adds no row.
		_, err = s.db.ExecContext(ctx, `UPDATE availability_season_reveal SET engaged_at=?,next_at=0 WHERE season_key=?`, f.at.Unix(), key)
	}
	if err != nil {
		s.revealMu.Lock()
		delete(s.revisitWritten, f.season)
		s.revealMu.Unlock()
		return
	}
	if nextTS > 0 {
		s.WakeSeasonRevisits()
		s.reportSeasonRevisit()
	}
}

// WakeSeasonRevisits makes the leader's follow timer read the next due look.
func (s *Service) WakeSeasonRevisits() {
	select {
	case s.revisitWake <- struct{}{}:
	default:
	}
}

func (s *Service) reportSeasonRevisit() {
	if s.d.ReportSeasonRevisit == nil {
		return
	}
	s.visibilityMu.Lock()
	defer s.visibilityMu.Unlock()
	if s.closed {
		return
	}
	s.bg.Go(func() {
		ctx, cancel := context.WithTimeout(s.bgCtx, 5*time.Second)
		defer cancel()
		s.d.ReportSeasonRevisit(ctx)
	})
}

// startSeasonRevisits runs the follow timer while ctx (the leader's term)
// and the service last.
func (s *Service) startSeasonRevisits(ctx context.Context) <-chan struct{} {
	if s.d.Search == nil || !s.hasSeasonRevealTable {
		return nil
	}
	s.visibilityMu.Lock()
	defer s.visibilityMu.Unlock()
	if s.closed {
		return nil
	}
	done := make(chan struct{})
	s.bg.Go(func() {
		defer close(done)
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(s.bgCtx, cancel)()
		s.runSeasonRevisits(ctx)
	})
	return done
}

// runSeasonRevisits looks at the due seasons, then sleeps until the next
// stored look or a wake. With nothing scheduled it arms no timer.
func (s *Service) runSeasonRevisits(ctx context.Context) {
	for ctx.Err() == nil {
		next := s.seasonRevisitPass(ctx)
		var fire <-chan time.Time
		var timer *time.Timer
		if !next.IsZero() {
			timer = time.NewTimer(max(0, next.Sub(s.now())))
			fire = timer.C
		}
		select {
		case <-ctx.Done():
		case <-s.revisitWake:
		case <-fire:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// seasonRevisitPass runs the looks due now and returns when the next one is
// due (zero: none is scheduled, or the database could not say).
func (s *Service) seasonRevisitPass(ctx context.Context) time.Time {
	if s.d.Search == nil || !s.seasonRevisitsReady(ctx) {
		return time.Time{}
	}
	if _, cfg := s.discoverySnap(); !cfg.Monitor || cfg.ModeFor(hiddenShows) != config.ModePlayable {
		return time.Time{}
	}
	now := s.now()
	rows, err := s.db.QueryContext(ctx, `SELECT season_key,next_at FROM availability_season_reveal
 WHERE next_at>0 AND next_at<=? ORDER BY next_at LIMIT ?`, now.Unix(), seasonRevisitBatch)
	if err != nil {
		return time.Time{}
	}
	type due struct{ key, next int64 }
	var work []due
	for rows.Next() {
		var d due
		if rows.Scan(&d.key, &d.next) == nil {
			work = append(work, d)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return time.Time{}
	}
	for _, d := range work {
		if ctx.Err() != nil {
			return time.Time{}
		}
		// Lease the look first: a look that ends without rescheduling
		// (cancelled, or a failed read) comes back after the cooldown
		// instead of at once. The reveal stores the real next look.
		var nextAt int64
		err := s.db.QueryRowContext(ctx, `UPDATE availability_season_reveal
 SET next_at=CASE WHEN engaged_at>=? THEN ? ELSE 0 END
 WHERE season_key=? AND next_at=? RETURNING next_at`,
			now.Add(-seasonFollowWindow).Unix(), now.Add(seasonRevealCooldown).Unix(), d.key, d.next).Scan(&nextAt)
		if err == sql.ErrNoRows {
			continue // a reveal moved it meanwhile
		}
		if err != nil {
			return time.Time{}
		}
		if nextAt > 0 {
			s.followUpSeason(ctx, core.RatingKey(d.key))
		}
	}
	var next sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(next_at) FROM availability_season_reveal WHERE next_at>0`).Scan(&next); err != nil || !next.Valid {
		return time.Time{}
	}
	return time.Unix(next.Int64, 0)
}

// followUpSeason runs one scheduled look unless a reveal of the season is
// already running; that reveal stores the next look itself.
func (s *Service) followUpSeason(ctx context.Context, season core.RatingKey) {
	s.revealMu.Lock()
	if s.revealInFlight == nil {
		s.revealInFlight = map[core.RatingKey]bool{}
	}
	if s.revealChecked == nil {
		s.revealChecked = map[core.RatingKey]time.Time{}
	}
	if s.revealInFlight[season] {
		s.revealMu.Unlock()
		return
	}
	s.revealInFlight[season] = true
	s.revealMu.Unlock()
	defer func() {
		s.revealMu.Lock()
		delete(s.revealInFlight, season)
		s.revealMu.Unlock()
	}()
	s.runRevealSeason(ctx, season, revealFollowUp)
}

const followBackfillPage = 500

// followSearchedSeasons pages through the seasons searched before follows
// were stored, by season key. The first call, which an online upgrade makes
// before the server listens, does nothing.
func followSearchedSeasons(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	if cursor == "" {
		return "0", false, nil
	}
	after, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		return cursor, false, err
	}
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(season_key) FROM (SELECT season_key FROM availability_season_reveal
 WHERE season_key>? ORDER BY season_key LIMIT ?) page`, after, followBackfillPage).Scan(&last); err != nil {
		return cursor, false, err
	}
	if !last.Valid {
		return cursor, true, nil
	}
	since := time.Now().Add(-seasonFollowWindow).Unix()
	if _, err := tx.ExecContext(ctx, `UPDATE availability_season_reveal SET engaged_at=checked_at,next_at=checked_at+?
 WHERE season_key>? AND season_key<=? AND engaged_at=0 AND next_at=0 AND checked_at>?`,
		int64(seasonRevealCooldown/time.Second), after, last.Int64, since); err != nil {
		return cursor, false, err
	}
	return strconv.FormatInt(last.Int64, 10), false, nil
}
