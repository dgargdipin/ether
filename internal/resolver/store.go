package resolver

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("resolver", 7, `ALTER TABLE resolver_availability ADD COLUMN profile_key TEXT NOT NULL DEFAULT '';`)
	store.Register("resolver", 1, `
CREATE TABLE resolver_bad (
  release_id TEXT PRIMARY KEY,
  reason TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE TABLE resolver_availability (
  rating_key INTEGER PRIMARY KEY,
  available INTEGER NOT NULL,
  checked_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE TABLE resolver_reputation (
  indexer TEXT PRIMARY KEY,
  successes INTEGER NOT NULL DEFAULT 0,
  failures INTEGER NOT NULL DEFAULT 0
);`)
}

type reputation struct{ successes, failures int }

func (r reputation) score() float64 {
	total := r.successes + r.failures
	if total < 3 {
		return 0
	}
	rate := float64(r.successes) / float64(total)
	return (rate - 0.5) * 10
}

func (s *Service) loadPersisted(ctx context.Context) {
	if s.db == nil {
		return
	}
	// Owner blocks (manual) never expire; automatic marks are loaded only
	// while inside badRetention of when they were last marked.
	rows, err := s.db.QueryContext(ctx, `SELECT release_id, reason, updated_at, manual FROM resolver_bad WHERE manual=1 OR updated_at>=?`, s.now().Add(-badRetention).Unix())
	if err == nil {
		defer rows.Close()
		s.mu.Lock()
		for rows.Next() {
			var id, reason string
			var at int64
			var manual int
			if rows.Scan(&id, &reason, &at, &manual) == nil {
				s.bad[id] = badMark{reason: reason, at: time.Unix(at, 0), manual: manual == 1}
			}
		}
		s.mu.Unlock()
		rows.Close()
	}
	s.loadContentIdentityState(ctx)
	s.loadRejections(ctx)
	s.loadTitleBlocks(ctx)
	s.loadPins(ctx)
	s.loadSourceOverrides(ctx)
	s.loadViewerChoices(ctx)
	s.loadReleaseTitles(ctx)
	s.loadSourceWait(ctx)
	rrows, err := s.db.QueryContext(ctx, `SELECT indexer, successes, failures FROM resolver_reputation`)
	if err == nil {
		defer rrows.Close()
		s.mu.Lock()
		for rrows.Next() {
			var name string
			var rep reputation
			if rrows.Scan(&name, &rep.successes, &rep.failures) == nil {
				s.reps[name] = rep
			}
		}
		s.mu.Unlock()
	}
}

// persistBad upserts a blocklist row. An automatic mark never downgrades
// an owner block: the owner's reason, source and manual flag survive it.
func (s *Service) persistBad(ctx context.Context, e BlockEntry) error {
	if s.db == nil {
		return nil
	}
	if foreground, _ := ctx.Value(requestBookkeepingKey{}).(bool); foreground {
		s.persistWrite(ctx, func(ctx context.Context) error { return s.persistBad(ctx, e) })
		return nil
	}
	err := writeBad(ctx, s.db, e, s.now().Unix())
	if err == nil {
		s.notify("bad:" + e.ReleaseID)
	}
	return err
}

func writeBad(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, e BlockEntry, now int64) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO resolver_bad(release_id, content_id, reason, created_at, name, indexer, rating_key, title_name, source, manual, updated_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(release_id) DO UPDATE SET
		   content_id=CASE WHEN excluded.content_id<>'' THEN excluded.content_id ELSE resolver_bad.content_id END,
		   reason=CASE WHEN resolver_bad.manual=1 AND excluded.manual=0 THEN resolver_bad.reason ELSE excluded.reason END,
		   name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE resolver_bad.name END,
		   indexer=CASE WHEN excluded.indexer<>'' THEN excluded.indexer ELSE resolver_bad.indexer END,
		   rating_key=CASE WHEN excluded.rating_key<>0 THEN excluded.rating_key ELSE resolver_bad.rating_key END,
		   title_name=CASE WHEN excluded.title_name<>'' THEN excluded.title_name ELSE resolver_bad.title_name END,
		   source=CASE WHEN excluded.manual=1 THEN excluded.source ELSE resolver_bad.source END,
		   manual=CASE WHEN excluded.manual=1 THEN 1 ELSE resolver_bad.manual END,
		   updated_at=excluded.updated_at`,
		e.ReleaseID, e.ContentID, e.Reason, now, e.Name, e.Indexer, int64(e.TitleKey), e.TitleName, e.Source, store.BoolInt(e.Manual), now)
	return err
}

func (s *Service) recordReputation(ctx context.Context, indexer string, success bool) {
	if backgroundNextEpisode(ctx) {
		return
	}
	if indexer == "" {
		return
	}
	s.mu.Lock()
	rep := s.reps[indexer]
	if success {
		rep.successes++
	} else {
		rep.failures++
	}
	s.reps[indexer] = rep
	s.mu.Unlock()
	s.persistWrite(ctx, func(ctx context.Context) error {
		if s.db != nil {
			col := "failures"
			if success {
				col = "successes"
			}
			_, err := s.db.ExecContext(ctx,
				`INSERT INTO resolver_reputation(indexer, `+col+`) VALUES (?,1)
			 ON CONFLICT(indexer) DO UPDATE SET `+col+`=resolver_reputation.`+col+`+1`, indexer)
			if err == nil {
				s.notify("reps")
			}
			return err
		}
		return nil
	})
}

type availEntry struct {
	policy    string
	checked   time.Time
	available bool
	expires   time.Time
}

func (s *Service) setAvailability(ctx context.Context, key int64, available bool, ttl time.Duration) {
	if backgroundNextEpisode(ctx) {
		return // a preparation sample carries no foreground availability verdict
	}
	if route, _ := ctx.Value(usenetRoutingKey{}).(*usenetRouting); !available && route != nil &&
		(!route.only && !route.fallback || route.qualityFallback != nil) {
		return
	}
	now := s.now()
	policy := s.availabilityProfileKey(ctx, core.RatingKey(key))
	exp := now.Add(ttl)
	s.mu.Lock()
	previous, known := s.avail[key]
	boundMap(s.avail, maxAvailEntries, func(e availEntry) bool { return now.After(e.expires) })
	s.avail[key] = availEntry{available: available, expires: exp, checked: now, policy: policy}
	if !known || now.After(previous.expires) || previous.available != available {
		s.availabilityGeneration++
	}
	s.trackAvailabilityLocked(key, exp)
	s.mu.Unlock()
	s.persistWrite(ctx, func(ctx context.Context) error {
		if s.db != nil {
			// The write may run after a newer verdict or a forget. Persist only
			// the verdict memory still holds, under the lock forget also takes.
			s.availPersistMu.Lock()
			defer s.availPersistMu.Unlock()
			s.mu.RLock()
			current, ok := s.avail[key]
			s.mu.RUnlock()
			if !ok || !current.checked.Equal(now) || current.available != available {
				return nil
			}
			v := 0
			if available {
				v = 1
			}
			_, err := s.db.ExecContext(ctx,
				`INSERT INTO resolver_availability(rating_key, available, checked_at, expires_at, profile_key) VALUES (?,?,?,?,?)
			 ON CONFLICT(rating_key) DO UPDATE SET available=excluded.available, checked_at=excluded.checked_at, expires_at=excluded.expires_at, profile_key=excluded.profile_key`,
				key, v, now.Unix(), exp.Unix(), policy)
			if err == nil {
				s.notify("avail:" + strconv.FormatInt(key, 10))
			}
			return err
		}
		return nil
	})
}

// lastUnavailableChecked peeks at the checked time of the most recent
// unavailable entry for key, even after that entry has expired for
// getAvailability/Available/KnownUnavailableSince. The in-memory map keeps
// expired entries until Prune or Forget/forgetAvailability drops them; a
// cluster hint evicts only the in-memory copy — the DB row remains and the
// peek re-reads it — and the DB query deliberately has no expires_at
// filter, so the recheck decision in Resolve does not depend on the entry
// still being live. An entry recording availability
// (available=true), or no entry at all, reports false. Clearing the entry
// (Forget, forgetAvailability) clears this peek too, since both read the
// same map row and DB row.
func (s *Service) lastUnavailableChecked(ctx context.Context, key int64) (time.Time, bool) {
	s.mu.RLock()
	e, ok := s.avail[key]
	s.mu.RUnlock()
	if ok {
		if e.available || e.policy != s.availabilityProfileKey(ctx, core.RatingKey(key)) {
			return time.Time{}, false
		}
		return e.checked, true
	}
	if s.db != nil {
		var v int
		var checked int64
		var policy string
		err := s.db.QueryRowContext(ctx,
			`SELECT available, checked_at, profile_key FROM resolver_availability WHERE rating_key=?`, key).Scan(&v, &checked, &policy)
		if err == nil {
			if v == 1 || policy != s.availabilityProfileKey(ctx, core.RatingKey(key)) {
				return time.Time{}, false
			}
			return time.Unix(checked, 0), true
		} else if err != sql.ErrNoRows {
			s.log.Debug("resolver last unavailable lookup failed", "err", err)
		}
	}
	return time.Time{}, false
}

func (s *Service) getAvailability(ctx context.Context, key int64) (availEntry, bool) {
	s.mu.RLock()
	e, ok := s.avail[key]
	s.mu.RUnlock()
	if ok {
		if s.now().After(e.expires) || e.policy != s.availabilityProfileKey(ctx, core.RatingKey(key)) {
			return availEntry{}, false
		}
		return e, true
	}
	if s.db != nil {
		var v int
		var exp, checked int64
		var policy string
		err := s.db.QueryRowContext(ctx,
			`SELECT available, expires_at,checked_at,profile_key FROM resolver_availability WHERE rating_key=?`, key).Scan(&v, &exp, &checked, &policy)
		if err == nil {
			e := availEntry{available: v == 1, expires: time.Unix(exp, 0), checked: time.Unix(checked, 0), policy: policy}
			if s.now().After(e.expires) || e.policy != s.availabilityProfileKey(ctx, core.RatingKey(key)) {
				return availEntry{}, false
			}
			now := s.now()
			s.mu.Lock()
			boundMap(s.avail, maxAvailEntries, func(e availEntry) bool { return now.After(e.expires) })
			s.avail[key] = e
			s.trackAvailabilityLocked(key, e.expires)
			s.mu.Unlock()
			return e, true
		} else if err != sql.ErrNoRows {
			s.log.Debug("resolver availability lookup failed", "err", err)
		}
	}
	return availEntry{}, false
}

// Availability is broad source evidence under the title's current home policy,
// rather than a guarantee for a specific viewer/device. Profile edits must not
// reuse either positive or negative evidence from a different library policy.
func (s *Service) availabilityProfileKey(ctx context.Context, key core.RatingKey) string {
	return s.ProfileForTitle(ctx, feedClient, nil, &core.Title{Key: key}).SelectionKey
}
