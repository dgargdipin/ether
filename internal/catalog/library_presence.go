package catalog

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 90, `CREATE INDEX IF NOT EXISTS catalog_titles_browse_rating_presence ON catalog_titles(type, content_rating_rank, browsable, key);`)
}

// HasBrowsable checks whether a library's browse scope has any matching title.
func (c *Catalog) HasBrowsable(ctx context.Context, f core.Filter) (bool, error) {
	f = c.viewerPaging(ctx, f)
	where, args, err := c.browseWhere(f)
	if err != nil {
		return false, err
	}
	query := func(ctx context.Context) (bool, error) {
		var present bool
		conn, err := store.ReadConn(ctx, c.metadataReader(ctx))
		if err != nil {
			return false, err
		}
		defer conn.Close()
		err = conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_titles t WHERE `+where+`)`, args...).Scan(&present)
		return present, err
	}
	// Browse totals use the same cache. Collection membership and watch state
	// can change without bumping the catalogue generation.
	if f.CollectionMembers != 0 || c.hasLiveCollectionLabels(f) || filterHasViewerState(f) || strings.Contains(where, "state_watch") {
		return query(ctx)
	}
	read := browseCountRead{
		key: "presence:" + c.browseCountKey(f),
		gen: c.writeGen.Load(), minute: c.minuteBucket(),
	}
	count := func(ctx context.Context) (int, error) {
		c.cacheMu.RLock()
		entry, ok := c.countCache[read.key]
		c.cacheMu.RUnlock()
		if ok && entry.gen == read.gen && entry.minute == read.minute {
			return entry.total, nil
		}
		present, err := query(ctx)
		if err != nil {
			return 0, err
		}
		total := 0
		if present {
			total = 1
		}
		c.cacheMu.Lock()
		if len(c.countCache) >= 1024 {
			c.countCache = map[string]cachedCount{}
		}
		c.countCache[read.key] = cachedCount{total: total, gen: read.gen, minute: read.minute, counted: time.Now()}
		c.cacheMu.Unlock()
		return total, nil
	}
	if core.PublishedAvailability(ctx) {
		n, err := count(ctx)
		return n != 0, err
	}
	n, err := c.countReads.Do(ctx, read, count)
	return n != 0, err
}
