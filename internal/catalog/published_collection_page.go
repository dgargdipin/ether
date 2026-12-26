package catalog

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// PublishedCollectionIDs selects visible stored cards before resolving their
// artwork and counts. The exception IDs have already passed serving-time rules.
func (c *Catalog) PublishedCollectionIDs(ctx context.Context, filter core.Filter, scope *core.Filter, exceptions []int64, after core.RatingKey, offset, limit int) ([]int64, error) {
	from, member, _, args, err := c.collectionCardQuery(ctx, filter, 0, "", "", nil, "", 0, 0)
	if err != nil {
		return nil, err
	}
	// Replace the spec parameter with the ordered outer row.
	member = strings.Replace(member, "m.spec_id=?", "m.spec_id=s.id", 1)
	args = args[1:]
	ordinary := "(s.browse_mode=1 AND s.browse_type=? AND s.build_hash<>'' AND s.item_count>0 AND EXISTS (SELECT 1 FROM " +
		from + " WHERE " + member + " LIMIT 1 OFFSET 0)"
	args = append([]any{filter.Type}, args...)
	if scope != nil {
		from, bind, err := c.publishedCollectionScope(ctx, *scope, "s.id")
		if err != nil {
			return nil, err
		}
		ordinary += " AND EXISTS (SELECT 1" + from + " LIMIT 1 OFFSET 0)"
		args = append(args, bind...)
	}
	where := " WHERE s.owner_user_id=0 AND (" + ordinary + ")"
	if len(exceptions) > 0 {
		ids := make([]string, len(exceptions))
		for i, id := range exceptions {
			ids[i] = strconv.FormatInt(id, 10)
		}
		where += " OR s.id IN (" + strings.Join(ids, ",") + ")"
	}
	where += ")"
	if after != 0 {
		base, _ := after.CollectionSection()
		var builtin, anchor, rank int64
		if err := c.db.QueryRowContext(ctx, "SELECT builtin,browse_anchor,browse_rank FROM collections_specs WHERE id=?", base.TMDB()).Scan(&builtin, &anchor, &rank); err != nil {
			return nil, err
		}
		where += " AND (-s.builtin,s.browse_anchor,s.browse_rank,s.id)>(?,?,?,?)"
		args = append(args, -builtin, anchor, rank, base.TMDB())
	}
	rows, err := c.db.QueryContext(ctx, "SELECT s.id FROM collections_specs s"+where+
		" ORDER BY -s.builtin,s.browse_anchor,s.browse_rank,s.id LIMIT ? OFFSET ?", append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// PublishedCollectionEvidence returns the same sample and count used by a
// plain card header, with indexed member probes for the selected IDs only.
func (c *Catalog) PublishedCollectionEvidence(ctx context.Context, filter core.Filter, scope *core.Filter, ids []int64, limit int) (map[int64]core.Title, map[int64]int, error) {
	samples, counts := make(map[int64]core.Title), make(map[int64]int)
	if len(ids) == 0 {
		return samples, counts, nil
	}
	from, where, _, args, err := c.collectionCardQuery(ctx, filter, 0, "", "", nil, "", 0, 0)
	if err != nil {
		return nil, nil, err
	}
	where = strings.Replace(where, "m.spec_id=?", "m.spec_id=r.spec_id", 1)
	args = args[1:]
	sample := "(SELECT t.key FROM " + from + " WHERE " + where + " LIMIT 1)"
	count := "(SELECT COUNT(*) FROM (SELECT DISTINCT t.key FROM " + from + " WHERE " + where + " LIMIT ?) visible_members)"
	encoded, _ := json.Marshal(ids)
	bind := append([]any{string(encoded)}, args...)
	bind = append(bind, limit)
	scopeCount := ""
	if scope != nil {
		from, scopeArgs, err := c.publishedCollectionScope(ctx, *scope, "r.spec_id")
		if err != nil {
			return nil, nil, err
		}
		scopeCount = ",(SELECT COUNT(*) FROM (SELECT DISTINCT cm.key" + from + " LIMIT 1025) scoped_members)"
		bind = append(bind, scopeArgs...)
	}
	bind = append(bind, args...)
	rows, err := c.db.QueryContext(ctx, "WITH requested(spec_id) AS ("+jsonIntegerRows(c.db)+") "+
		"SELECT r.spec_id,t.key,t.type,t.poster,t.backdrop,"+count+scopeCount+
		" FROM requested r CROSS JOIN catalog_titles t WHERE t.key="+sample, bind...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var n int
		var title core.Title
		var scoped int
		dest := []any{&id, &title.Key, &title.Type, &title.PosterPath, &title.BackdropPath, &n}
		if scope != nil {
			dest = append(dest, &scoped)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, nil, err
		}
		if scope != nil {
			n = min(n, scoped)
		}
		samples[id], counts[id] = title, n
	}
	return samples, counts, rows.Err()
}

// publishedCollectionScope shares the member-first predicate used for existing
// scoped counts. specID is a fixed SQL column from the surrounding query.
func (c *Catalog) publishedCollectionScope(ctx context.Context, scope core.Filter, specID string) (string, []any, error) {
	where, args, err := c.collectionMemberPredicate(ctx, scope)
	return " FROM collections_members cm CROSS JOIN catalog_titles t WHERE cm.spec_id=" + specID +
		" AND cm.shared=1 AND t.key=cm.key AND " + where, args, err
}
