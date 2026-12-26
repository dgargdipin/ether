package pluginitems

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	libraryTitleAscendingIndex = "plugin_items_title_ascending"
	// Every level is non-null, so this includes all rows. PostgreSQL cannot
	// infer the expression from a plain level equality. Only the ordered
	// library path opts in, leaving level-filtered scans on the level index.
	libraryTitleAscendingPredicate = "length(level) >= 0"
)

func init() {
	store.RegisterAfter("plugin_library_browse_order", "pluginitems")
	store.Register("plugin_library_browse_order", 1, `
CREATE INDEX IF NOT EXISTS plugin_items_added_ascending ON plugin_items(library_id, added_at, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_title_ascending ON plugin_items(library_id, sort_title, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_title_descending ON plugin_items(library_id, sort_title DESC, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_level_added_asc ON plugin_items(library_id, level, added_at, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_level_added_desc ON plugin_items(library_id, level, added_at DESC, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_level_released_asc ON plugin_items(library_id, level, released, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_level_released_desc ON plugin_items(library_id, level, released DESC, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_level_title_desc ON plugin_items(library_id, level, sort_title DESC, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_projected_count ON plugin_items(library_id, level, rating_level, released, item_ref);
`)
	store.Register("plugin_library_browse_order", 2, `SELECT 1;`)
	store.RegisterDialect("plugin_library_browse_order", 2, store.Postgres, `
DROP INDEX IF EXISTS `+libraryTitleAscendingIndex+`;
CREATE INDEX `+libraryTitleAscendingIndex+` ON plugin_items(library_id, sort_title, item_ref)
WHERE `+libraryTitleAscendingPredicate+`;
`)
}

// The protocol order keeps refs ascending in both directions. For descending
// sorts use two index ranges so even a tie spanning the library can seek
// directly to its next ref.
func libraryBrowseRanges(plan browseQueryPlan, col, kind string, cursor browseCursor, desc bool) []browseRange {
	where, args := plan.baseWhere, plan.baseArgs
	if cursor.ItemRef == "" {
		return []browseRange{{where, args}}
	}
	var value any = cursor.IntVal
	if kind == "str" {
		value = cursor.StrVal
	}
	column := "i." + col
	if !desc {
		return []browseRange{{
			where + " AND (" + column + ", i.item_ref) > (?, ?)",
			append(append([]any(nil), args...), value, cursor.ItemRef),
		}}
	}
	return []browseRange{
		{where + " AND " + column + " = ? AND i.item_ref > ?", append(append([]any(nil), args...), value, cursor.ItemRef)},
		{where + " AND " + column + " < ?", append(append([]any(nil), args...), value)},
	}
}

func (s *Service) browseRanges(ctx context.Context, plan browseQueryPlan, spans []browseRange, order string, limit int) ([]core.KindItem, error) {
	isPG := store.DialectOf(s.db) == store.Postgres
	var items []core.KindItem
	for _, span := range spans {
		query, args := plan.pageSQLAndArgs(isPG, prefixedItemCols("i."), span.where, span.args, order, limit-len(items))
		restore, err := s.preferLibraryOrder(ctx, plan)
		if err != nil {
			return nil, err
		}
		page, err := s.queryItems(ctx, query, args, false)
		restoreErr := restore()
		if err != nil {
			return nil, err
		}
		if restoreErr != nil {
			return nil, restoreErr
		}
		items = append(items, page...)
		if len(items) == limit {
			break
		}
	}
	return items, nil
}

func libraryBrowseIndex(col string, desc, singleLevel bool) string {
	if singleLevel {
		switch col {
		case "added_at":
			if desc {
				return "plugin_items_level_added_desc"
			}
			return "plugin_items_level_added_asc"
		case "released":
			if desc {
				return "plugin_items_level_released_desc"
			}
			return "plugin_items_level_released_asc"
		case "sort_title":
			if desc {
				return "plugin_items_level_title_desc"
			}
			return "plugin_items_level_sort"
		}
	}
	switch col {
	case "added_at":
		if desc {
			return "plugin_items_added"
		}
		return "plugin_items_added_ascending"
	case "released":
		if desc {
			return "plugin_items_released"
		}
		return "plugin_items_released_ascending"
	case "sort_title":
		if desc {
			return "plugin_items_title_descending"
		}
		return libraryTitleAscendingIndex
	}
	return ""
}

func sqliteLibraryBrowseIndex(col string, singleLevel bool) string {
	// Scan the leading sort column in either direction. SQLite sorts only
	// a tie group when the scan reverses the secondary reference order.
	desc := !singleLevel && (col == "added_at" || col == "released")
	return libraryBrowseIndex(col, desc, singleLevel)
}

// preferLibraryOrder scopes PostgreSQL's planner preference to an ordered
// page statement. LIMIT is small, but on a freshly loaded table PostgreSQL
// can cost a competing rating index plus a sort below the ordered index.
func (s *Service) preferLibraryOrder(ctx context.Context, plan browseQueryPlan) (func() error, error) {
	if plan.keyIndex == "" || store.DialectOf(s.db) != store.Postgres {
		return func() error { return nil }, nil
	}
	tx := s.snapshot(ctx).tx
	var sortSetting, incrementalSetting string
	err := tx.QueryRowContext(ctx, `SELECT current_setting('enable_sort'), current_setting('enable_incremental_sort')`).Scan(&sortSetting, &incrementalSetting)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `SELECT set_config('enable_sort','off',true), set_config('enable_incremental_sort','off',true)`)
	if err != nil {
		return nil, err
	}
	restored := false
	return func() error {
		if restored {
			return nil
		}
		restored = true
		_, err := tx.ExecContext(ctx, `SELECT set_config('enable_sort',?,true), set_config('enable_incremental_sort',?,true)`, sortSetting, incrementalSetting)
		return err
	}, nil
}

// ProjectedBrowseVisibility compiles the viewer rule against the same row
// that supplies the page order and exact total.
func (s *Service) ProjectedBrowseVisibility(policy *libraryfilter.Filter, typ core.MediaType, genreKeys []string) (string, []any, bool) {
	return policy.ProjectedPluginShown(typ, genreKeys, store.DialectOf(s.db))
}

// Resolve the thresholds in the browse read snapshot. A later catalogue
// write could insert a date within the gap, so these bounds must not cross
// snapshot boundaries.
func (s *Service) projectedReleasePredicate(ctx context.Context, q BrowseQuery) (string, []any, error) {
	home, cinema, err := s.PluginBrowseReleaseBoundary(ctx, q.LibraryID, q.ProjectedReleaseOldest, q.ProjectedReleaseUpcoming)
	if err != nil {
		return "", nil, err
	}
	where := "i.released>0"
	var args []any
	if home > 0 {
		where += " AND i.released<?"
		args = append(args, home)
	}
	if cinema > 0 {
		where += " OR i.released>=?"
		args = append(args, cinema)
	}
	return where, args, nil
}

type pluginReleaseBoundary struct {
	revision             uint64
	homeFrom, cinemaFrom int64
	home, cinema         int64
	hasUpcoming          bool
}

// PluginBrowseReleaseBoundary identifies the next stored date on each side of
// the digital admission window. The identity changes only when that boundary
// passes an item. The caller also keys its count on the catalogue data revision.
func (s *Service) PluginBrowseReleaseBoundary(ctx context.Context, library core.LibraryID, oldest, upcoming time.Time) (int64, int64, error) {
	revision, err := s.catalogueRevision(ctx)
	if err != nil {
		return 0, 0, err
	}
	current := pluginReleaseBoundary{
		revision: revision.data, homeFrom: pluginHomeReleaseCutoff(oldest),
		cinemaFrom: upcoming.Unix(), hasUpcoming: !upcoming.IsZero(),
	}
	s.countCacheMu.RLock()
	cached, ok := s.releaseBoundaries[library]
	s.countCacheMu.RUnlock()
	if ok && cached.revision == current.revision && cached.hasUpcoming == current.hasUpcoming &&
		current.homeFrom >= cached.homeFrom && (cached.home == 0 || current.homeFrom <= cached.home) &&
		(!current.hasUpcoming || current.cinemaFrom >= cached.cinemaFrom &&
			(cached.cinema == 0 || current.cinemaFrom < cached.cinema)) {
		return cached.home, cached.cinema, nil
	}

	const nextHome = `SELECT COALESCE((SELECT released FROM plugin_items
		WHERE library_id=? AND released>0 AND released>=? ORDER BY released LIMIT 1),0)`
	query := nextHome + ", 0"
	args := []any{int64(library), current.homeFrom}
	if current.hasUpcoming {
		query = nextHome + `, COALESCE((SELECT released FROM plugin_items
			WHERE library_id=? AND released>0 AND released>? ORDER BY released LIMIT 1),0)`
		args = append(args, int64(library), current.cinemaFrom)
	}
	// A caller outside a read transaction may see a write between the
	// cache lookup and this statement. Store under the revision read with
	// the dates, so an older snapshot cannot pick up the newer bounds.
	query += ", (SELECT revision FROM plugin_catalogue_revision WHERE id=1)"
	if err := s.catalogueReader(ctx).QueryRowContext(ctx, query, args...).Scan(&current.home, &current.cinema, &current.revision); err != nil {
		return 0, 0, err
	}
	s.countCacheMu.Lock()
	if len(s.releaseBoundaries) >= maxCountCacheEntries {
		clear(s.releaseBoundaries)
	}
	if s.releaseBoundaries == nil {
		s.releaseBoundaries = make(map[core.LibraryID]pluginReleaseBoundary)
	}
	s.releaseBoundaries[library] = current
	s.countCacheMu.Unlock()
	return current.home, current.cinema, nil
}

func pluginHomeReleaseCutoff(oldest time.Time) int64 {
	cutoff := oldest.Unix()
	if oldest.Nanosecond() != 0 {
		cutoff++
	}
	return cutoff
}
