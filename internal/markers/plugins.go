package markers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("markers", 2, `CREATE TABLE markers_plugin_cache(rating_key INTEGER NOT NULL,runtime_ms INTEGER NOT NULL,source TEXT NOT NULL,ranges TEXT NOT NULL,expires_at INTEGER NOT NULL,PRIMARY KEY(rating_key,runtime_ms,source));`)
}

// PutPlugin stores a background result separately for each source.
func (s *Service) PutPlugin(ctx context.Context, key core.RatingKey, d time.Duration, source string, ranges []Marker) error {
	if s.o.DB == nil || source == "" {
		return errors.New("marker cache requires database and source")
	}
	for i := range ranges {
		if !valid(ranges[i], d) {
			return errors.New("invalid marker range")
		}
		ranges[i].Source = source
	}
	raw, err := json.Marshal(ranges)
	if err != nil {
		return err
	}
	_, err = s.o.DB.ExecContext(ctx, `INSERT INTO markers_plugin_cache VALUES(?,?,?,?,?) ON CONFLICT(rating_key,runtime_ms,source) DO UPDATE SET ranges=excluded.ranges,expires_at=excluded.expires_at`, int64(key), d.Milliseconds(), source, string(raw), s.o.Now().Add(s.o.TTL).Unix())
	return err
}

func (s *Service) mergeSources(ctx context.Context, key core.RatingKey, d time.Duration, chapters, introdb []Marker) ([]Marker, error) {
	if enabled, _, _, _ := s.lookup(); !enabled {
		introdb = nil
	}
	var order []string
	if s.o.Config != nil {
		order = s.o.Config().SourceOrder
	}
	skipdb := s.skipDBEnabled()
	if len(order) == 0 {
		order = []string{"chapter", "theintrodb"}
		if skipdb {
			order = append(order, SkipDBSource)
		}
	} else if skipdb && !slices.Contains(order, SkipDBSource) {
		order = append(slices.Clone(order), SkipDBSource)
	}
	var out []Marker
	var problems []error
	seen := map[string]bool{}
	claimed := map[string]bool{}
	for _, source := range order {
		if seen[source] || (source == SkipDBSource && !skipdb) {
			continue
		}
		seen[source] = true
		var rows []Marker
		switch source {
		case "chapter":
			rows = chapters
		case "theintrodb":
			rows = introdb
		default:
			var err error
			rows, err = s.cachedPlugin(ctx, key, d, source)
			if err != nil {
				problems = append(problems, err)
			}
		}
		first := len(out)
		for _, m := range dropMovieBumpers(key, rows) {
			if !claimed[m.Type] && valid(m, d) {
				out = append(out, m)
			}
		}
		// A winning source may contribute more than one range of its kind.
		for _, m := range out[first:] {
			claimed[m.Type] = true
		}
	}
	return out, errors.Join(problems...)
}

func (s *Service) cachedPlugin(ctx context.Context, key core.RatingKey, d time.Duration, source string) ([]Marker, error) {
	if s.o.DB == nil {
		return nil, nil
	}
	var raw string
	err := s.o.DB.QueryRowContext(ctx, `SELECT ranges FROM markers_plugin_cache WHERE rating_key=? AND runtime_ms=? AND source=? AND expires_at>?`, int64(key), d.Milliseconds(), source, s.o.Now().Unix()).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read marker cache for %s: %w", source, err)
	}
	var rows []Marker
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		return nil, fmt.Errorf("decode marker cache for %s: %w", source, err)
	}
	return rows, nil
}

// DeletePlugin removes cached results when a plugin is disabled or removed.
func (s *Service) DeletePlugin(ctx context.Context, source string) error {
	if s.o.DB == nil {
		return nil
	}
	_, err := s.o.DB.ExecContext(ctx, `DELETE FROM markers_plugin_cache WHERE source=?`, source)
	return err
}

func init() {
	store.Register("markers", 3, `CREATE TABLE markers_refresh_queue(rating_key INTEGER NOT NULL,runtime_ms INTEGER NOT NULL,last_played INTEGER NOT NULL,PRIMARY KEY(rating_key,runtime_ms));`)
}

type RefreshTarget struct {
	Key        core.RatingKey
	Duration   time.Duration
	LastPlayed time.Time
}

// RememberRefreshTarget persists the bounded set of recently played and upcoming titles.
func (s *Service) RememberRefreshTarget(ctx context.Context, key core.RatingKey, duration time.Duration) error {
	if s.o.DB == nil {
		return nil
	}
	now := s.o.Now().Unix()
	_, err := s.o.DB.ExecContext(ctx, `INSERT INTO markers_refresh_queue VALUES(?,?,?) ON CONFLICT(rating_key,runtime_ms) DO UPDATE SET last_played=excluded.last_played`, int64(key), duration.Milliseconds(), now)
	return err
}

// ForgetRefreshTarget drops a title that no longer exists from the queue.
func (s *Service) ForgetRefreshTarget(ctx context.Context, key core.RatingKey) error {
	if s.o.DB == nil {
		return nil
	}
	_, err := s.o.DB.ExecContext(ctx, `DELETE FROM markers_refresh_queue WHERE rating_key=?`, int64(key))
	return err
}

func (s *Service) RefreshTargets(ctx context.Context) ([]RefreshTarget, error) {
	if s.o.DB == nil {
		return nil, nil
	}
	cutoff := s.o.Now().Add(-30 * 24 * time.Hour).Unix()
	_, err := s.o.DB.ExecContext(ctx, `DELETE FROM markers_refresh_queue WHERE last_played<?`, cutoff)
	if err != nil {
		return nil, err
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT rating_key,runtime_ms,last_played FROM markers_refresh_queue ORDER BY last_played DESC LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RefreshTarget
	for rows.Next() {
		var key, ms, at int64
		if err := rows.Scan(&key, &ms, &at); err != nil {
			return nil, err
		}
		out = append(out, RefreshTarget{core.RatingKey(key), time.Duration(ms) * time.Millisecond, time.Unix(at, 0)})
	}
	return out, rows.Err()
}
