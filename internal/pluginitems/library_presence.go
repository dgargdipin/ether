package pluginitems

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("pluginitems", 32, `CREATE INDEX IF NOT EXISTS plugin_items_library_rating_presence ON plugin_items(library_id, rating_level, item_ref);`)
}

// HasRatedItems checks the indexed rating range without counting or projecting items.
func (s *Service) HasRatedItems(ctx context.Context, q BrowseQuery) (bool, error) {
	ctx, done, err := s.beginCatalogueRead(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	q.AnyLevel = true
	q.seek = true
	plan, err := s.buildBrowsePlan(ctx, q, "", "", "sort_title", "text", false, false, 1, browseTallyInfo{})
	if err != nil || plan.empty {
		return false, err
	}
	if q.MemberRefs != nil || q.CollectionID > 0 {
		query, args := plan.pageSQLAndArgs(store.DialectOf(s.db) == store.Postgres,
			"i.item_ref", plan.baseWhere, plan.baseArgs, "i.item_ref", 1)
		var present bool
		err := s.catalogueReader(ctx).QueryRowContext(ctx, "SELECT EXISTS ("+query+")", args...).Scan(&present)
		return present, err
	}
	where, args := plan.fullWhereAndArgs()
	gen, minute := s.snapshot(ctx).revision.data, s.countMinuteBucket()
	key := browseCountCacheKey("rated-presence", where, args)
	cacheable := !strings.Contains(where, "state_watch")
	if cacheable {
		if n, ok := s.countCacheGet(key, gen, minute); ok {
			return n != 0, nil
		}
	}
	var present bool
	if err = s.catalogueReader(ctx).QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM plugin_items i WHERE `+where+`)`, args...).Scan(&present); err != nil {
		return false, err
	}
	n := 0
	if present {
		n = 1
	}
	if cacheable {
		s.countCachePut(key, n, gen, minute)
	}
	return present, nil
}
