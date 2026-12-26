package catalog

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// indexedSeasonCoordinates selects the same show override and first matching
// library default as readShowOrders. The coordinate join is a key lookup
// inside the count/page predicate and never hydrates a child title.
func (c *Catalog) indexedSeasonCoordinates(ctx context.Context, alias string, choices []core.IndexedEpisodeOrderChoice) (string, []any, error) {
	show := alias + ".show_key"
	if alias == "e" {
		show = "COALESCE(NULLIF(e.show_key,0),CASE WHEN e.key>=4000000000000000 AND e.key<5000000000000000 THEN 2000000000000000+(e.key-4000000000000000)/10000000 END)"
	}
	options := []string{
		"SELECT 0 AS priority, 'manual' AS provider, 'aired' AS order_kind, CAST(0 AS BIGINT) AS library_id FROM catalog_titles t WHERE t.key=" + show + " AND t.manual_type='show'",
		"SELECT 1, provider, order_kind, -1 FROM catalog_episode_order WHERE show_key=" + show,
	}
	var args []any
	for i, choice := range choices {
		order := choice.Order
		if order.Source == "" {
			order = tmdbAired
		}
		where, bind, err := c.browseWhereForCandidates(ctx, membershipFilter(choice.Membership), true, browseAllTiers, c.config(), c.now().Unix(), false, true)
		if err != nil {
			return "", nil, err
		}
		options = append(options, fmt.Sprintf("SELECT %d, CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS BIGINT) FROM catalog_titles t WHERE t.key=%s AND (%s)", i+2, show, where))
		args = append(args, order.Source, order.Kind, choice.LibraryID)
		args = append(args, bind...)
	}
	options = append(options, fmt.Sprintf("SELECT %d, 'tmdb', 'aired', 0", len(choices)+2))
	with := "WITH selected_order AS (SELECT * FROM (" + strings.Join(options, " UNION ALL ") + ") AS orders ORDER BY priority LIMIT 1)," +
		" projected_order AS (SELECT t.key AS show_key,t.tmdb_id,CASE WHEN o.library_id>=0 AND o.provider='tmdb' AND o.order_kind='aired' AND t.tmdb_id=0 AND t.tvdb>0" +
		" AND (t.key>=2900000000000000 OR o.library_id=0) THEN 'tvdb' ELSE o.provider END AS provider,o.order_kind" +
		" FROM selected_order o LEFT JOIN catalog_titles t ON t.key=" + show + "),"
	layout := "(o.provider<>'tmdb' OR o.order_kind<>'aired' OR o.show_key>=2900000000000000)"
	byOrder := func(row string) string {
		return row + ".show_key=o.show_key AND " + row + ".provider=o.provider AND " + row + ".order_kind=o.order_kind"
	}
	if alias == "s" {
		return with + " coordinates AS (SELECT COALESCE(m.season,s.season) AS season_number,0 AS episode_number,COALESCE(m.title,s.title) AS season_name" +
			" FROM projected_order o LEFT JOIN catalog_order_seasons m ON " + byOrder("m") + " AND m.season_key=s.key AND " + layout + ") ", args, nil
	}
	return with + " coordinates AS (SELECT COALESCE(m.season,e.season) AS season_number,COALESCE(m.episode,e.episode) AS episode_number,COALESCE(n.title,e.season_title) AS season_name" +
		" FROM projected_order o LEFT JOIN catalog_order_episodes m ON " + byOrder("m") + " AND m.episode_key=e.key AND " + layout +
		" LEFT JOIN catalog_order_seasons n ON " + byOrder("n") + " AND n.season=COALESCE(m.season," +
		// A canonical special that does not occur in the selected provider
		// order retains season zero and uses that order's special title.
		"CASE WHEN o.provider<>'tmdb' AND o.tmdb_id>0 AND o.show_key<2900000000000000 AND e.season=0" +
		" AND e.key>=4000000000000000+o.tmdb_id*10000000 AND e.key<4000000000010000+o.tmdb_id*10000000 THEN 0 END)) ", args, nil
}

func (c *Catalog) indexedSeasonCondition(ctx context.Context, alias string, policy *core.IndexedSeasonFilter) (string, []any, error) {
	if policy == nil {
		return "", nil, nil
	}
	dialect := store.DialectOf(c.db)
	number, name := alias+".season", alias+".season_title"
	if alias == "s" {
		name = alias + ".title"
	}
	var projection string
	var positionArgs []any
	wrap := func(predicate string, args []any) (string, []any, error) {
		var conditions []string
		if predicate != "" {
			conditions = append(conditions, predicate)
		}
		if policy.SearchNumber != nil {
			conditions = append(conditions, number+"=?")
			args = append(args, *policy.SearchNumber)
		}
		if policy.RegularOnly && alias == "e" {
			conditions = append(conditions, number+"<>0")
		}
		if len(conditions) == 0 {
			return "", nil, nil
		}
		predicate = strings.Join(conditions, " AND ")
		if projection != "" {
			return "(" + projection + "SELECT " + predicate + " FROM coordinates)", append(positionArgs, args...), nil
		}
		return predicate, args, nil
	}
	if c.canProjectAlternateOrders() {
		var err error
		projection, positionArgs, err = c.indexedSeasonCoordinates(ctx, alias, policy.OrderChoices)
		if err != nil {
			return "", nil, err
		}
		number, name = "season_number", "season_name"
	}
	// The whitespace set is Go's strings.TrimSpace. Retain a stored name
	// containing only whitespace as empty, rather than substituting a name.
	const spaces = "'\t\n\v\f\r \u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000'"
	fallbackName := "CASE WHEN " + number + "=0 THEN 'Specials' ELSE 'Season ' || CAST(" + number + " AS TEXT) END"
	trim := "TRIM"
	if dialect == store.Postgres {
		trim = "BTRIM"
	}
	name = trim + "(COALESCE(NULLIF(" + name + ",'')," + fallbackName + ")," + spaces + ")"
	folded := "unicode_lower(" + name + ")"
	specialName := "REPLACE(" + folded + ",'ſ','s')"
	if dialect == store.Postgres {
		folded = `(ether_search_lower(` + name + `) COLLATE "C")`
		// Match Go EqualFold's long-s spelling of the literal Specials.
		specialName = "REPLACE(" + folded + ",'ſ','s')"
	}
	special := "(" + number + "=0 OR " + specialName + "='specials'"
	if alias == "e" {
		special += " OR (e.key<" + strconv.FormatInt(episodeKeyEnd, 10) + " AND e.key / 10000 % 1000=0)"
	}
	special += ")"

	if len(policy.Libraries) == 0 {
		if policy.ShowSpecials {
			return wrap("", nil)
		}
		return wrap("NOT "+special, nil)
	}

	// The numerically smallest applicable decision wins.
	const hideRule, showRule, customOn, customOff, defaultOn, defaultOff = "0", "1", "2", "3", "4", "5"
	builtin := defaultOff
	if policy.ShowSpecials {
		builtin = defaultOn
	}
	decisions := []string{"SELECT " + builtin + " AS decision"}
	switchCanHide := !policy.ShowSpecials
	var args []any
	for _, lib := range policy.Libraries {
		f, err := libraryfilter.CompilePolicy(lib.Rules, "show")
		if err != nil {
			return "", nil, err
		}
		fallback := builtin
		if lib.ShowSpecials != nil {
			fallback = customOff
			if *lib.ShowSpecials {
				fallback = customOn
			} else {
				switchCanHide = true
			}
		}
		if !f.HasSeasonRules() && fallback == builtin {
			continue
		}
		decision, values := f.SeasonDecisionSQL(dialect, number, folded, hideRule, showRule, fallback)
		query := "SELECT " + decision
		args = append(args, values...)
		if lib.Membership != nil {
			where, values, err := c.browseWhereMode(ctx, membershipFilter(*lib.Membership), true)
			if err != nil {
				return "", nil, err
			}
			query += " WHERE EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=" + alias + ".show_key AND " + where + " LIMIT 1 OFFSET 0)"
			args = append(args, values...)
		}
		decisions = append(decisions, query)
	}
	// Hide decisions always reject the row. Switches only affect specials.
	predicate := "(SELECT MIN(decision) FROM (" + strings.Join(decisions, " UNION ALL ") + ") AS season_decisions)"
	if !switchCanHide {
		return wrap(predicate+"<>"+hideRule, args)
	}
	return wrap(predicate+" NOT IN ("+hideRule+", CASE WHEN "+special+" THEN "+customOff+" ELSE -1 END, CASE WHEN "+special+" THEN "+defaultOff+" ELSE -1 END)", args)
}

func indexedSeasonMembershipUncacheable(policy *core.IndexedSeasonFilter) bool {
	if policy != nil {
		if len(policy.OrderChoices) > 0 {
			return true
		}
		for _, lib := range policy.Libraries {
			if lib.Membership != nil {
				return true
			}
		}
	}
	return false
}
