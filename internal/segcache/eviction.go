package segcache

import (
	"database/sql"
	"errors"
)

// EvictionTarget returns the title and pins for a single cached release.
// A pin-only entry can still be cleared from the owner console.
func (c *Cache) EvictionTarget(id string) (title string, pins []string, found bool, err error) {
	if c.shared != nil {
		s := c.shared
		ctx, cancel := s.context()
		defer cancel()
		err = s.db.QueryRowContext(ctx, `SELECT title FROM segcache_releases WHERE release_id=? AND segments>0`, id).Scan(&title)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", nil, false, err
		}
		found = err == nil
		rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT reason FROM segcache_pins
			WHERE release_id=? AND (expires=0 OR expires>`+s.nowSQL()+`)`, id)
		if err != nil {
			return "", nil, false, err
		}
		defer rows.Close()
		for rows.Next() {
			var reason string
			if err := rows.Scan(&reason); err != nil {
				return "", nil, false, err
			}
			pins = append(pins, reason)
		}
		return title, pins, found || len(pins) != 0, rows.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	pins = sortedReasons(c.pins[id])
	r := c.rels[id]
	if r != nil && len(r.segs) > 0 {
		return r.experience.Title, pins, true, nil
	}
	return "", pins, len(pins) > 0, nil
}
