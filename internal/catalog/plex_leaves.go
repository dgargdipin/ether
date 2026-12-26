package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "catalog_plex_leaves"
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, `
CREATE INDEX catalog_plex_leaves_order ON catalog_titles(show_key,(season=0),season,episode,key,released_ts,release_known)
WHERE type='episode' AND adult=0 AND key<5000000000000000;
`)
}

// LeafPage uses the canonical mirror when its completeness has already
// been established. Cold and alternate provider layouts retain their detail
// path, which determines the episode set as part of opening the item.
func (c *Catalog) LeafPage(ctx context.Context, parent core.Title, f core.Filter, offset, limit int) (core.Page, bool, error) {
	if parent.Key.Allocated() || parent.ManualType != "" {
		return core.Page{}, false, nil
	}
	show := parent.Key
	if parent.Type == core.TypeSeason {
		show = parent.ShowKey
		if show == 0 {
			show = parent.Key.Parent()
		}
	}
	_, root, order, err := c.orderForParent(ctx, show)
	if err != nil || root == nil || providerLayout(root, order) {
		return core.Page{}, false, err
	}
	if parent.Type == core.TypeShow {
		gen, bucket := c.writeGen.Load(), c.minuteBucket()
		c.cacheMu.RLock()
		mirror, ok := c.grandCache[show]
		c.cacheMu.RUnlock()
		if !ok || !mirror.completeEpisodes || mirror.gen != gen || mirror.minute != bucket {
			return core.Page{}, false, nil
		}
	} else {
		if parent.ChildCount <= 0 {
			return core.Page{}, false, nil
		}
		complete, err := c.seasonMirrored(ctx, show.TMDB(), parent.Season, parent.ChildCount)
		if err != nil || !complete {
			return core.Page{}, false, err
		}
		f.EpisodeSeasonKey = parent.Key
	}
	f.Type, f.EpisodeShowKey = core.TypeEpisode, show
	f = c.viewerPaging(ctx, f)
	where, args, err := c.storedEpisodesWhere(ctx, f)
	if err != nil {
		return core.Page{}, true, err
	}
	where += " AND e.key<5000000000000000"
	// The canonical show listing uses only episodes from an aired season.
	// A metadata-free mirror can also carry episodes with no season rows.
	if parent.Type == core.TypeShow {
		// Both the count and the page can look up this show's season set once.
		// A correlated EXISTS can make PostgreSQL hash aired seasons across the catalog.
		seasons := " FROM catalog_titles sn" + c.indexedBy("catalog_titles_show_seasons") +
			" WHERE sn.show_key=? AND sn.type='season'"
		where += " AND (" + c.keySubqueryCondition("e.season", "SELECT sn.season"+seasons+" AND sn.released_ts<=? ORDER BY sn.season")
		args = append(args, show, c.now().Unix())
		if !c.TMDBConfigured() {
			where += " OR NOT EXISTS (SELECT 1" + seasons + " LIMIT 1)"
			args = append(args, show)
		}
		where += ")"
	}
	from := " FROM catalog_titles e" + c.indexedBy("catalog_plex_leaves_order") + " CROSS JOIN catalog_titles t WHERE t.key=e.show_key AND "
	page := core.Page{TotalExact: true}
	if err := c.db.QueryRowContext(ctx, "SELECT COUNT(*)"+from+where, args...).Scan(&page.Total); err != nil {
		return core.Page{}, true, err
	}
	if offset < page.Total && limit > 0 {
		order := "(e.season=0), e.season, e.episode, e.key"
		query := "SELECT " + prefixedCols("result") + " FROM (SELECT e.key" + from + where +
			" ORDER BY " + order + " LIMIT ? OFFSET ?) p JOIN catalog_titles result ON result.key=p.key ORDER BY " +
			strings.ReplaceAll(order, "e.", "result.")
		page.Items, err = c.queryPagedTitles(ctx, query, append(args, limit, offset)...)
	}
	return page, true, err
}
