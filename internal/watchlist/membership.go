package watchlist

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// Membership reads one viewer/title pair across current watchlist sources.
// The latest stored source timestamp matches Items' existing ordering. It is
// an observation or import time, not the title's date added and not
// necessarily the upstream addition time. A zero timestamp is unknown rather
// than the Unix epoch.
func (s *Service) Membership(ctx context.Context, userID int64, key core.RatingKey) (bool, *time.Time, error) {
	if userID <= 0 || !key.Valid() {
		return false, nil, core.ErrUnauthorized
	}
	var count int
	var added sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),MAX(added) FROM watchlist_items WHERE user_id=? AND item_key=?`, userID, key).Scan(&count, &added)
	if err != nil {
		return false, nil, err
	}
	if count == 0 {
		return false, nil, nil
	}
	if !added.Valid || added.Int64 <= 0 {
		return true, nil, nil
	}
	at := time.Unix(added.Int64, 0).UTC()
	return true, &at, nil
}

// OrderedKeys returns the viewer's distinct watchlist keys, most recently
// added first, across all sources. It backs the collection read directly
// from the same store Remind/Membership use, independent of Home-row policy.
func (s *Service) OrderedKeys(ctx context.Context, userID int64) ([]core.RatingKey, error) {
	if userID <= 0 {
		return nil, core.ErrUnauthorized
	}
	rows, err := s.db.QueryContext(ctx, `SELECT item_key FROM watchlist_items WHERE user_id=? GROUP BY item_key ORDER BY MAX(added) DESC, item_key ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []core.RatingKey{}
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// ContainsForAnyViewer reports whether either title is on at least one watchlist.
func (s *Service) ContainsForAnyViewer(ctx context.Context, key, parent core.RatingKey) bool {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_items WHERE item_key IN (?,?))`, key, parent).Scan(&found)
	return err == nil && found
}

// MembershipPage reads the newest source record per saved title. A source name
// breaks ties within a title; it never changes the title's place in the list.
func (s *Service) MembershipPage(ctx context.Context, viewer *core.User, offset, limit int, language string) (frontend.PersonalListPage, error) {
	if viewer == nil || viewer.ID <= 0 {
		return frontend.PersonalListPage{}, core.ErrUnauthorized
	}
	if offset < 0 || limit < 1 || limit > 200 || offset > int(^uint(0)>>1)-limit {
		return frontend.PersonalListPage{}, core.ErrNotAvailable
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT w.item_key,w.title,EXISTS (
			SELECT 1 FROM watchlist_items ready
			WHERE ready.user_id=w.user_id AND ready.item_key=w.item_key AND ready.available>0
		) FROM watchlist_items w
		WHERE w.user_id=? AND NOT EXISTS (
			SELECT 1 FROM watchlist_items other
			WHERE other.user_id=w.user_id AND other.item_key=w.item_key
			AND (other.added>w.added OR (other.added=w.added AND other.source<w.source))
		)
		ORDER BY w.added DESC,w.item_key,w.source LIMIT ? OFFSET ?`, viewer.ID, limit+1, offset)
	if err != nil {
		return frontend.PersonalListPage{}, err
	}
	defer rows.Close()
	page := frontend.PersonalListPage{Titles: map[core.RatingKey]core.Title{}, Badges: map[core.RatingKey]string{}}
	seen := 0
	labels, now := watchlistLabels(language), s.o.Now()
	type listed struct {
		title     core.Title
		available bool
	}
	var read []listed
	for rows.Next() {
		if seen == limit {
			page.NextOffset = offset + seen
			break
		}
		seen++
		var key core.RatingKey
		var raw string
		var available bool
		if err := rows.Scan(&key, &raw, &available); err != nil {
			return frontend.PersonalListPage{}, err
		}
		var title core.Title
		if err := json.Unmarshal([]byte(raw), &title); err != nil {
			return frontend.PersonalListPage{}, err
		}
		if title.Key == key {
			read = append(read, listed{title, available})
		}
	}
	if err := rows.Err(); err != nil {
		return frontend.PersonalListPage{}, err
	}
	// The page's titles are checked against one read of policy evidence.
	titles := make([]core.Title, len(read))
	for i := range read {
		titles[i] = read[i].title
	}
	policyCtx := s.policyFor(ctx, viewer, titles)
	for _, item := range read {
		title, key := item.title, item.title.Key
		if !s.allowedForSet(policyCtx, viewer, &title) {
			continue
		}
		page.Keys = append(page.Keys, key)
		page.Titles[key] = title
		if !item.available || !title.IsReleased(now) {
			page.Badges[key] = labels.badge
		}
	}
	return page, nil
}
