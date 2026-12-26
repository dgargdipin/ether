package libraryfilter

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// WithPluginCatalogues restricts the plugin policy to the chosen attached
// catalogue IDs. A container belongs to the sources of its descendants.
func (f *Filter) WithPluginCatalogues(field string, sources []string) *Filter {
	out := &Filter{}
	if f != nil {
		*out = *f
	}
	out.pluginCatalogueSQL = "(1=0 AND (%s))"
	out.pluginCatalogueArgs = nil
	if len(sources) == 0 {
		return out
	}
	out.pluginCatalogueSQL = `EXISTS (
		WITH RECURSIVE descendants(item_ref, depth) AS (
			SELECT i.item_ref, 0
			UNION ALL
			SELECT child.item_ref, descendants.depth+1
			FROM descendants JOIN plugin_items child ON child.parent_ref=descendants.item_ref
			WHERE child.library_id=i.library_id AND descendants.depth<4
		)
		SELECT 1 FROM descendants
		JOIN plugin_items i ON i.item_ref=descendants.item_ref
		WHERE EXISTS (
			SELECT 1 FROM plugin_item_fields source_field
			WHERE source_field.item_ref=i.item_ref AND source_field.field=?
			AND source_field.v_text IN (` + strings.Repeat("?,", len(sources)-1) + `?)
		) AND (%s)
	)`
	out.pluginCatalogueArgs = make([]any, 1, len(sources)+1)
	out.pluginCatalogueArgs[0] = field
	for _, source := range sources {
		out.pluginCatalogueArgs = append(out.pluginCatalogueArgs, source)
	}
	return out
}

// WithPluginDiscoveryScope adds a host-owned indexed catalogue predicate.
// It is independent of viewer Rules and also applies to explicit searches.
func (f *Filter) WithPluginDiscoveryScope(predicate string) *Filter {
	if f.HasPluginDiscoveryScope() {
		return f
	}
	out := &Filter{}
	if f != nil {
		*out = *f
	}
	out.pluginDiscoverySQL = predicate
	return out
}

func (f *Filter) HasPluginDiscoveryScope() bool {
	return f != nil && f.pluginDiscoverySQL != ""
}

func (f *Filter) hasPluginCatalogueScope() bool {
	return f.pluginCatalogueSQL != "" || f.pluginDiscoverySQL != ""
}

func (f *Filter) pluginCataloguePredicate(policy string) string {
	scope := policy
	if f.pluginCatalogueSQL != "" {
		scope = fmt.Sprintf(f.pluginCatalogueSQL, policy)
	} else if f.pluginDiscoverySQL != "" {
		scope = "(" + policy + ")"
	}
	if f.pluginDiscoverySQL != "" {
		scope = "(" + scope + ") AND (" + f.pluginDiscoverySQL + ")"
	}
	return scope
}

// ForPluginCataloguePreview counts only items in the library's source pool.
func (f *Filter) ForPluginCataloguePreview() *Filter {
	if f == nil || !f.hasPluginCatalogueScope() {
		return f
	}
	out := *f
	out.pluginCataloguePreview = true
	return &out
}

// PluginCatalogueScope returns the selected source pool without applying rules.
func (f *Filter) PluginCatalogueScope() (string, []any) {
	if f == nil || !f.hasPluginCatalogueScope() {
		return "1=1", nil
	}
	return f.pluginCataloguePredicate("1=1"), f.pluginCatalogueArgs
}

// PluginSQLHidden compiles the same ordered policy against plugin_items AS i.
// fields maps the rule vocabulary onto declared, indexed plugin field keys.
func (f *Filter) PluginSQLHidden(typ core.MediaType, fields map[string]string) (string, []any) {
	return f.PluginSQLHiddenForViewer(typ, fields, 0)
}

// PluginSQLHiddenForViewer compiles the ordered policy against plugin_items AS i,
// binding viewer-state conditions whose userId is 0 to viewerID.
func (f *Filter) PluginSQLHiddenForViewer(typ core.MediaType, fields map[string]string, viewerID int64) (string, []any) {
	if f == nil {
		return "0=1", nil
	}
	bound := f.bindPluginViewer(viewerID)
	q, args := bound.SQLHiddenForType(typ)
	q = pluginSQL(q, typ, fields)
	if f.hasPluginCatalogueScope() {
		q = "NOT (" + f.pluginCataloguePredicate("NOT ("+q+")") + ")"
		args = append(append([]any{}, f.pluginCatalogueArgs...), args...)
		if f.pluginCataloguePreview {
			scope, scopeArgs := f.PluginCatalogueScope()
			q = "(" + q + ") AND (" + scope + ")"
			args = append(args, scopeArgs...)
		}
	}
	return q, args
}

// PluginSQLShownForViewer compiles the visible predicate against plugin_items AS i,
// keeping single allow-rule policies (such as Smart View tab filters) sargable
// without a wrapping CASE expression.
func (f *Filter) PluginSQLShownForViewer(typ core.MediaType, fields map[string]string, viewerID int64) (string, []any) {
	if f == nil {
		return "1=1", nil
	}
	bound := f.bindPluginViewer(viewerID)
	q, args := bound.SQLShownForType(typ)
	q = pluginSQL(q, typ, fields)
	if f.hasPluginCatalogueScope() {
		q = f.pluginCataloguePredicate(q)
		args = append(append([]any{}, f.pluginCatalogueArgs...), args...)
	}
	return q, args
}

// HasPositiveViewerFilter reports whether f is a single allow-rule filter whose
// top-level AND clauses include a positive viewer-state semi-join (so SQLite
// should drive from the viewer's small state/favorites/watchlist table via
// plugin_items(seq) instead of scanning the library).
func (f *Filter) HasPositiveViewerFilter() bool {
	if f == nil || f.movieFallback != "hide" || f.showFallback != "hide" || len(f.rules) != 1 || f.rules[0].action != "show" {
		return false
	}
	r := f.rules[0]
	if r.match == "any" && len(r.rules) > 1 {
		return false
	}
	for _, c := range r.rules {
		if conditionHasPositiveViewer(c) {
			return true
		}
	}
	return false
}

func conditionHasPositiveViewer(c condition) bool {
	if c.field == "group" {
		if c.op == "is" {
			for _, child := range c.children {
				if conditionHasPositiveViewer(child) {
					return true
				}
			}
		}
		return false
	}
	if c.field != "viewer" || c.op != "is" || c.predicate == nil || c.predicate.Group == nil {
		return false
	}
	g := c.predicate.Group
	return (g.Watched != nil && *g.Watched) ||
		(g.Unwatched != nil && !*g.Unwatched) ||
		(g.InProgress != nil && *g.InProgress) ||
		(g.History != nil && *g.History) ||
		(g.Favorite != nil && *g.Favorite) || g.RatingAtLeast != nil ||
		(g.Watchlist != nil && *g.Watchlist) ||
		(g.OnWatchlist != nil && *g.OnWatchlist) ||
		g.LastViewedAfter > 0 || g.LastViewedBefore > 0
}

func (f *Filter) bindPluginViewer(viewerID int64) *Filter {
	if f == nil || !f.HasViewerState() {
		return f
	}
	out := *f
	out.rules = append([]rule(nil), f.rules...)
	var bind func(condition) condition
	bind = func(c condition) condition {
		if c.field == "viewer" && c.predicate != nil && c.predicate.Group != nil {
			q, args := compilePluginViewerGroup(c.predicate.Group, viewerID)
			c.predicateSQL = q
			c.predicateArgs = args
		}
		if len(c.children) > 0 {
			c.children = append([]condition(nil), c.children...)
			for i, child := range c.children {
				c.children[i] = bind(child)
			}
		}
		return c
	}
	for i, g := range out.rules {
		g.rules = append([]condition(nil), g.rules...)
		for j, c := range g.rules {
			g.rules[j] = bind(c)
		}
		out.rules[i] = g
	}
	return &out
}

func compilePluginViewerGroup(g *core.FilterGroup, viewerID int64) (string, []any) {
	if g == nil {
		return "1=0", nil
	}
	uid := g.UserID
	if uid <= 0 {
		uid = viewerID
	}
	keyBase := core.PluginKeyOffset
	keyEnd := core.PluginKeyOffset + core.PluginKeyMaxSeq

	var parts []string
	var args []any

	addWatch := func(cond string, want bool) {
		if uid <= 0 {
			if want {
				parts = append(parts, "1=0")
			} else {
				parts = append(parts, "1=1")
			}
			return
		}
		if want {
			parts = append(parts, fmt.Sprintf("i.seq IN (SELECT w.rating_key-%d FROM state_watch w WHERE w.user_id=? AND w.rating_key>%d AND w.rating_key<%d AND %s)", keyBase, keyBase, keyEnd, cond))
		} else {
			parts = append(parts, fmt.Sprintf("NOT EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=%d+i.seq AND %s)", keyBase, cond))
		}
		args = append(args, uid)
	}

	if g.Watched != nil {
		addWatch("w.view_count>0", *g.Watched)
	}
	if g.Unwatched != nil {
		addWatch("w.view_count>0", !*g.Unwatched)
	}
	if g.InProgress != nil {
		addWatch("w.view_offset_ns>0", *g.InProgress)
	}
	if g.History != nil {
		if uid <= 0 {
			if *g.History {
				parts = append(parts, "1=0")
			} else {
				parts = append(parts, "1=1")
			}
		} else {
			// Roll descendant watch activity up through parent_ref (up to the
			// 5-level plugin hierarchy) so container shelves (for example
			// "Jump back in" albums when tracks were played) match without
			// scanning plugin_items: every branch drives from state_watch and
			// walks plugin_items by seq/item_ref PK.
			rolledSubq := pluginHistoryRefs()
			if *g.History {
				parts = append(parts, "i.item_ref IN ("+rolledSubq+")")
			} else {
				parts = append(parts, "i.item_ref NOT IN ("+rolledSubq+")")
			}
			args = append(args, uid, uid, uid, uid, uid)
		}
	}
	if g.RatingAtLeast != nil {
		q, a := pluginRatingSeqs(uid, *g.RatingAtLeast)
		parts = append(parts, "i.seq IN ("+q+")")
		args = append(args, a...)
	}
	if g.Favorite != nil {
		if uid <= 0 {
			if *g.Favorite {
				parts = append(parts, "1=0")
			} else {
				parts = append(parts, "1=1")
			}
		} else if *g.Favorite {
			q, a := pluginFavoriteSeqs(uid)
			parts = append(parts, "i.seq IN ("+q+")")
			args = append(args, a...)
		} else {
			parts = append(parts, fmt.Sprintf("NOT EXISTS (SELECT 1 FROM favorites_items fav WHERE fav.viewer_id=? AND fav.kind='title' AND fav.subject_id=CAST((%d+i.seq) AS TEXT))", keyBase))
			args = append(args, uid)
		}
	}
	addWatchlist := func(want bool) {
		if uid <= 0 {
			if want {
				parts = append(parts, "1=0")
			} else {
				parts = append(parts, "1=1")
			}
			return
		}
		if want {
			parts = append(parts, fmt.Sprintf("i.seq IN (SELECT w.item_key-%d FROM watchlist_items w WHERE w.user_id=? AND w.item_key>%d AND w.item_key<%d)", keyBase, keyBase, keyEnd))
		} else {
			parts = append(parts, fmt.Sprintf("NOT EXISTS (SELECT 1 FROM watchlist_items w WHERE w.user_id=? AND w.item_key=%d+i.seq)", keyBase))
		}
		args = append(args, uid)
	}
	if g.OnWatchlist != nil {
		addWatchlist(*g.OnWatchlist)
	}
	if g.Watchlist != nil {
		addWatchlist(*g.Watchlist)
	}
	if g.LastViewedAfter > 0 || g.LastViewedBefore > 0 {
		if uid <= 0 {
			parts = append(parts, "1=0")
		} else {
			const maxSeconds = int64(9223372036)
			p := fmt.Sprintf("i.seq IN (SELECT w.rating_key-%d FROM state_watch w WHERE w.user_id=? AND w.rating_key>%d AND w.rating_key<%d AND w.last_viewed_at>0", keyBase, keyBase, keyEnd)
			args = append(args, uid)
			if g.LastViewedAfter > 0 {
				if g.LastViewedAfter > maxSeconds {
					p += " AND 1=0"
				} else {
					p += " AND w.last_viewed_at>=?"
					args = append(args, g.LastViewedAfter*1_000_000_000)
				}
			}
			if g.LastViewedBefore > 0 && g.LastViewedBefore < maxSeconds {
				p += " AND w.last_viewed_at<?"
				args = append(args, (g.LastViewedBefore+1)*1_000_000_000)
			}
			parts = append(parts, p+")")
		}
	}
	if g.StateField != "" {
		if uid <= 0 {
			parts = append(parts, "1=0")
		} else {
			col, scale := pluginViewerStateColumn(g.StateField)
			op := sqlStateOperator(g.StateOperator)
			if col == "" || op == "" {
				parts = append(parts, "1=0")
			} else if g.StateField == "viewOffset" || g.StateField == "lastViewedAt" || g.StateField == "lastRatedAt" {
				parts = append(parts, fmt.Sprintf("COALESCE((SELECT %s FROM state_watch w WHERE w.user_id=? AND w.rating_key=%d+i.seq),0)%s?", col, keyBase, op))
				args = append(args, uid, g.StateValue*scale)
			} else {
				parts = append(parts, fmt.Sprintf("EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=%d+i.seq AND %s%s?)", keyBase, col, op))
				args = append(args, uid, g.StateValue)
			}
		}
	}
	if len(parts) == 0 {
		return "1=0", nil
	}
	return strings.Join(parts, " AND "), args
}

func pluginHistoryRefs() string {
	keyBase := core.PluginKeyOffset
	keyEnd := keyBase + core.PluginKeyMaxSeq
	watchCond := fmt.Sprintf("w.user_id=? AND w.rating_key>%d AND w.rating_key<%d AND (w.last_viewed_at>0 OR w.view_count>0 OR w.view_offset_ns>0)", keyBase, keyEnd)
	return fmt.Sprintf(
		`SELECT p0.item_ref FROM state_watch w JOIN plugin_items p0 ON p0.seq = w.rating_key - %d WHERE %s
UNION
SELECT p0.parent_ref FROM state_watch w JOIN plugin_items p0 ON p0.seq = w.rating_key - %d WHERE %s AND p0.parent_ref <> ''
UNION
SELECT p1.parent_ref FROM state_watch w JOIN plugin_items p0 ON p0.seq = w.rating_key - %d JOIN plugin_items p1 ON p1.item_ref = p0.parent_ref WHERE %s AND p0.parent_ref <> '' AND p1.parent_ref <> ''
UNION
SELECT p2.parent_ref FROM state_watch w JOIN plugin_items p0 ON p0.seq = w.rating_key - %d JOIN plugin_items p1 ON p1.item_ref = p0.parent_ref JOIN plugin_items p2 ON p2.item_ref = p1.parent_ref WHERE %s AND p0.parent_ref <> '' AND p1.parent_ref <> '' AND p2.parent_ref <> ''
UNION
SELECT p3.parent_ref FROM state_watch w JOIN plugin_items p0 ON p0.seq = w.rating_key - %d JOIN plugin_items p1 ON p1.item_ref = p0.parent_ref JOIN plugin_items p2 ON p2.item_ref = p1.parent_ref JOIN plugin_items p3 ON p3.item_ref = p2.parent_ref WHERE %s AND p0.parent_ref <> '' AND p1.parent_ref <> '' AND p2.parent_ref <> '' AND p3.parent_ref <> ''`,
		keyBase, watchCond,
		keyBase, watchCond,
		keyBase, watchCond,
		keyBase, watchCond,
		keyBase, watchCond,
	)
}

// PluginShelfViewerRefs returns candidates for policies whose allow rules
// all require viewer activity. The candidate set grows with viewer state,
// independent of the library size. The full rule remains the final check.
func (f *Filter) PluginShelfViewerRefs(viewer int64) (string, []any) {
	if f == nil || f.movieFallback != "hide" || f.showFallback != "hide" {
		return "", nil
	}
	var arms []string
	var args []any
	for _, rule := range f.rules {
		if rule.action != "show" {
			continue
		}
		sql, binds := pluginShelfConditionRefs(rule.rules, rule.match == "any", viewer)
		if sql == "" {
			return "", nil
		}
		arms = append(arms, sql)
		args = append(args, binds...)
	}
	return strings.Join(arms, " UNION "), args
}

func pluginShelfConditionRefs(conditions []condition, anyMatch bool, viewer int64) (string, []any) {
	var arms []string
	var args []any
	for _, c := range conditions {
		var sql string
		var binds []any
		if c.field == "group" && c.op != "isNot" {
			sql, binds = pluginShelfConditionRefs(c.children, c.op == "in", viewer)
		} else if conditionHasPositiveViewer(c) {
			sql, binds = pluginShelfActivityRefs(c.predicate.Group, viewer)
		}
		if sql == "" {
			if anyMatch {
				return "", nil
			}
			continue
		}
		if !anyMatch {
			return sql, binds
		}
		arms = append(arms, sql)
		args = append(args, binds...)
	}
	return strings.Join(arms, " UNION "), args
}

func pluginShelfActivityRefs(g *core.FilterGroup, viewer int64) (string, []any) {
	if g.UserID > 0 {
		viewer = g.UserID
	}
	if viewer <= 0 {
		return "SELECT item_ref FROM plugin_items WHERE 0=1", nil
	}
	if g.History != nil && *g.History {
		return pluginHistoryRefs(), []any{viewer, viewer, viewer, viewer, viewer}
	}
	var source string
	var args []any
	base := core.PluginKeyOffset
	end := base + core.PluginKeyMaxSeq
	switch {
	case g.RatingAtLeast != nil:
		source, args = pluginRatingSeqs(viewer, *g.RatingAtLeast)
	case g.Favorite != nil && *g.Favorite:
		source, args = pluginFavoriteSeqs(viewer)
	case g.Watchlist != nil && *g.Watchlist || g.OnWatchlist != nil && *g.OnWatchlist:
		source = fmt.Sprintf("SELECT item_key-%d AS seq FROM watchlist_items WHERE user_id=? AND item_key>%d AND item_key<%d", base, base, end)
		args = []any{viewer}
	default:
		condition := "last_viewed_at>0"
		if g.Watched != nil && *g.Watched || g.Unwatched != nil && !*g.Unwatched {
			condition = "view_count>0"
		} else if g.InProgress != nil && *g.InProgress {
			condition = "view_offset_ns>0"
		}
		source = fmt.Sprintf("SELECT rating_key-%d AS seq FROM state_watch WHERE user_id=? AND rating_key>%d AND rating_key<%d AND %s", base, base, end, condition)
		args = []any{viewer}
	}
	return "SELECT i.item_ref FROM (" + source + ") state_candidates JOIN plugin_items i ON i.seq=state_candidates.seq", args
}

func pluginRatingSeqs(uid int64, minimum float64) (string, []any) {
	if uid <= 0 {
		return "SELECT CAST(NULL AS BIGINT) AS seq WHERE 1=0", nil
	}
	base := core.PluginKeyOffset
	return fmt.Sprintf("SELECT w.rating_key-%d AS seq FROM state_watch w WHERE w.user_id=? AND w.rating_key>%d AND w.rating_key<%d AND w.user_rating>=?", base, base, base+core.PluginKeyMaxSeq), []any{uid, minimum}
}

func pluginFavoriteSeqs(uid int64) (string, []any) {
	if uid <= 0 {
		return "SELECT CAST(NULL AS BIGINT) AS seq WHERE 1=0", nil
	}
	base := core.PluginKeyOffset
	return fmt.Sprintf("SELECT CAST(fav.subject_id AS BIGINT)-%d AS seq FROM favorites_items fav WHERE fav.viewer_id=? AND fav.kind='title' AND fav.subject_id>='%d' AND fav.subject_id<'%d'", base, base+1, base+core.PluginKeyMaxSeq), []any{uid}
}

// PluginRatingCandidateSeqs returns a viewer-state candidate set for a single
// allow rule involving ratings. The full policy still filters those candidates.
func (f *Filter) PluginRatingCandidateSeqs(viewerID int64) (string, []any) {
	if f == nil || f.movieFallback != "hide" || f.showFallback != "hide" || len(f.rules) != 1 || f.rules[0].action != "show" {
		return "", nil
	}
	r := f.rules[0]
	q, args, rating := pluginViewerCandidates(r.rules, r.match == "any", viewerID)
	if !rating {
		return "", nil
	}
	return q, args
}

func pluginViewerCandidates(conditions []condition, anyMatch bool, viewerID int64) (string, []any, bool) {
	var parts []string
	var args []any
	var rating bool
	for _, c := range conditions {
		var q string
		var a []any
		var rated bool
		switch {
		case c.field == "group" && c.op != "isNot":
			q, a, rated = pluginViewerCandidates(c.children, c.op == "in", viewerID)
		case c.field == "viewer" && c.op == "is":
			g := c.predicate.Group
			uid := g.UserID
			if uid <= 0 {
				uid = viewerID
			}
			if g.RatingAtLeast != nil {
				q, a = pluginRatingSeqs(uid, *g.RatingAtLeast)
				rated = true
			} else if g.Favorite != nil && *g.Favorite {
				q, a = pluginFavoriteSeqs(uid)
			}
		}
		if !anyMatch && rated {
			return q, a, true
		}
		if anyMatch && q == "" {
			return "", nil, false
		}
		if q != "" && (anyMatch || len(parts) == 0) {
			parts = append(parts, q)
			args = append(args, a...)
		}
		rating = rating || rated
	}
	return strings.Join(parts, " UNION "), args, rating
}

func pluginViewerStateColumn(field string) (string, int64) {
	switch field {
	case "viewCount":
		return "w.view_count", 1
	case "viewOffset":
		return "w.view_offset_ns", 1_000_000
	case "lastViewedAt":
		return "w.last_viewed_at/1000000000", 1
	case "lastRatedAt":
		return "w.rating_at/1000000000", 1
	default:
		return "", 0
	}
}

func sqlStateOperator(op string) string {
	switch op {
	case "=", "==":
		return "="
	case "!=", "!==":
		return "<>"
	case "<<", "<":
		return "<"
	case "<<=", "<=":
		return "<="
	case ">>", ">":
		return ">"
	case ">>=", ">=":
		return ">="
	default:
		return ""
	}
}

func pluginSQL(q string, typ core.MediaType, fields map[string]string) string {
	q = strings.ReplaceAll(q, "t.type", "'"+string(typ)+"'")
	for _, pair := range [][2]string{{"year", "year"}, {"rating", "rating"}} {
		q = strings.ReplaceAll(q, "t."+pair[0], "i."+pair[1])
	}
	q = strings.ReplaceAll(q, "t.content_rating_rank", "i.rating_level")
	for _, pair := range [][2]string{{"votes", "vote_count"}, {"popularity", "popularity"}, {"runtime", "runtime_sec"}, {"language", "language"}} {
		expr := "0"
		column := "v_int + pf.v_real"
		if pair[0] == "language" {
			expr = "''"
			column = "v_text"
		}
		if key := fields[pair[0]]; key != "" {
			expr = "COALESCE((SELECT pf." + column + " FROM plugin_item_fields pf WHERE pf.item_ref=i.item_ref AND pf.field='" + strings.ReplaceAll(key, "'", "''") + "' LIMIT 1)," + expr + ")"
		}
		q = strings.ReplaceAll(q, "t."+pair[1], expr)
	}
	for _, pair := range [][2]string{{"genre", "genres"}, {"studio", "studios"}, {"country", "countries"}, {"keyword", "keywords"}} {
		key := strings.ReplaceAll(fields[pair[0]], "'", "''")
		for _, alias := range []string{"lf", "co"} {
			q = strings.ReplaceAll(q, "FROM catalog_"+pair[1]+" "+alias+" WHERE "+alias+".key=t.key", "FROM plugin_item_fields "+alias+" WHERE "+alias+".item_ref=i.item_ref AND "+alias+".field='"+key+"'")
			q = strings.ReplaceAll(q, alias+"."+pair[0], alias+".v_text")
		}
	}
	return q
}

// PluginCatchCountsSQLForViewer counts the first matching rule for each plugin
// item, binding viewer-state conditions whose userId is 0 to viewerID.
func (f *Filter) PluginCatchCountsSQLForViewer(typ core.MediaType, fields map[string]string, viewerID int64) (string, []any) {
	if f == nil {
		return "", nil
	}
	bound := f.bindPluginViewer(viewerID)
	q, args := bound.CatchCountsSQL()
	return pluginSQL(q, typ, fields), args
}

// CompilePluginPolicy rejects catalogue-only conditions instead of silently
// treating an unsupported plugin condition as a non-match. declared maps the
// kind's indexed field keys to their declared types; nil means the library's
// kind is unknown, so only built-in conditions compile. It takes plain types,
// not the plugin declaration, so this package never imports internal/plugins.
func CompilePluginPolicy(specs []core.LibraryExclusion, fallback string, declared map[string]string) (*Filter, error) {
	var browse BrowseCompiler
	if declared != nil {
		types := declared
		browse = func(key string, raw json.RawMessage) (string, []any, error) {
			if _, ok := types[key]; !ok && !envelopeFacet(key) {
				return "", nil, fmt.Errorf("unknown browse condition %q", key)
			}
			values, err := textValues(raw)
			if err != nil { // Facet values travel as text, including numeric/bool fields.
				var scalar any
				if json.Unmarshal(raw, &scalar) != nil || scalar == nil {
					return "", nil, fmt.Errorf("%s needs a facet value", key)
				}
				switch scalar.(type) {
				case float64, bool:
					values = []string{fmt.Sprint(scalar)}
				default:
					return "", nil, err
				}
			}
			if len(values) == 0 || len(values) > 100 {
				return "", nil, fmt.Errorf("%s needs 1–100 values", key)
			}
			for _, value := range values {
				if strings.TrimSpace(value) == "" {
					return "", nil, fmt.Errorf("%s needs a facet value", key)
				}
			}
			var where strings.Builder
			var args []any
			AppendPluginFacetClauses(&where, &args, map[string][]string{key: values}, types)
			return strings.TrimPrefix(where.String(), " AND "), args, nil
		}
	}
	f, err := compilePolicy(specs, fallback, browse, true)
	if err != nil {
		return nil, MarkInvalidFilter(err)
	}
	var validate func(condition) error
	validate = func(c condition) error {
		if c.field == "viewer" {
			if c.predicate == nil || c.predicate.Group == nil {
				return fmt.Errorf("invalid viewer condition")
			}
			if sf := c.predicate.Group.StateField; sf != "" {
				if col, _ := pluginViewerStateColumn(sf); col == "" {
					return fmt.Errorf("viewer state field %q is only available for catalogue sources", sf)
				}
			}
		} else if c.field == "title" || (c.predicate != nil && c.predicateSQL == "") {
			return fmt.Errorf("condition %q is only available for catalogue sources", c.field)
		}
		for _, child := range c.children {
			if err := validate(child); err != nil {
				return err
			}
		}
		return nil
	}
	for _, g := range f.rules {
		for _, c := range g.rules {
			if err := validate(c); err != nil {
				return nil, MarkInvalidFilter(err)
			}
		}
	}
	return f, nil
}

// ValidatePluginManifestPolicy validates a manifest-declared view tab filter
// against the kind's declared indexed fields (declared) and rule-field aliases
// (ruleFields), plus viewer-state conditions. Unlike owner rules, manifest tabs
// cannot reference built-in fields (such as genre or studio) that are not
// backed by a declared indexed field on the kind.
func ValidatePluginManifestPolicy(specs []core.LibraryExclusion, fallback string, declared map[string]string, ruleFields map[string]string) error {
	f, err := CompilePluginPolicy(specs, fallback, declared)
	if err != nil {
		return err
	}
	var check func(condition) error
	check = func(c condition) error {
		switch c.field {
		case "group":
			for _, child := range c.children {
				if err := check(child); err != nil {
					return err
				}
			}
		case "viewer", "year", "rating":
		default:
			if strings.HasPrefix(c.field, "browse:") {
				return nil
			}
			if ruleFields[c.field] == "" {
				return fmt.Errorf("field %q is not a declared indexed field on this kind", c.field)
			}
		}
		return nil
	}
	for _, g := range f.rules {
		for _, c := range g.rules {
			if err := check(c); err != nil {
				return MarkInvalidFilter(err)
			}
		}
	}
	return nil
}

// PluginScoreFloor returns a necessary catalogue score for a simple allow
// policy. Callers still apply the original predicate, including its scope
// and viewer-specific conditions.
func (f *Filter) PluginScoreFloor() float64 {
	if f == nil || f.movieFallback != "hide" || f.showFallback != "hide" || len(f.rules) != 1 {
		return 0
	}
	r := f.rules[0]
	if r.action != "show" || (r.match == "any" && len(r.rules) > 1) {
		return 0
	}
	var floor float64
	for _, c := range r.rules {
		if c.field == "rating" && len(c.nums) > 0 && (c.op == "gte" || c.op == "is" || c.op == "between") {
			floor = max(floor, c.nums[0])
		}
	}
	return floor
}

// PluginOnlyScoreFloor identifies policies whose complete admission
// predicate is a lower bound on the catalogue score.
func (f *Filter) PluginOnlyScoreFloor() (float64, bool) {
	if f.Passive() {
		return 0, true
	}
	if f.hasPluginCatalogueScope() || f.movieFallback != "hide" || f.showFallback != "hide" || len(f.rules) != 1 {
		return 0, false
	}
	r := f.rules[0]
	if r.action != "show" || r.typ != "mixed" || len(r.rules) != 1 {
		return 0, false
	}
	c := r.rules[0]
	if c.field != "rating" || c.op != "gte" || len(c.nums) != 1 || c.nums[0] <= 0 {
		return 0, false
	}
	return c.nums[0], true
}

// PluginRequiredTextFacets returns necessary indexed equalities from a
// conjunctive allow rule. The caller still evaluates the complete policy.
func (f *Filter) PluginRequiredTextFacets() []core.KindBrowseFacetAlt {
	if f == nil || f.movieFallback != "hide" || f.showFallback != "hide" || len(f.rules) != 1 {
		return nil
	}
	r := f.rules[0]
	if r.action != "show" || (r.match == "any" && len(r.rules) > 1) {
		return nil
	}
	var facets []core.KindBrowseFacetAlt
	var visit func(condition)
	visit = func(c condition) {
		if c.field == "group" && c.op == "is" {
			for _, child := range c.children {
				visit(child)
			}
			return
		}
		if c.op == "is" {
			if facet, ok := c.pluginTextFacet(); ok {
				facets = append(facets, facet)
			}
		}
	}
	for _, c := range r.rules {
		visit(c)
	}
	return facets
}

// pluginTextFacet recognizes the portable text predicate saved at compile time.
// Numeric and people facets may also use EXISTS but have different predicates.
func (c condition) pluginTextFacet() (core.KindBrowseFacetAlt, bool) {
	field, browse := strings.CutPrefix(c.field, "browse:")
	if !browse || !strings.HasPrefix(c.predicateSQL, pluginTextFacetExists+" AND f.v_text IN (") || len(c.predicateArgs) < 2 {
		return core.KindBrowseFacetAlt{}, false
	}
	facet := core.KindBrowseFacetAlt{Field: field}
	for _, raw := range c.predicateArgs[1:] {
		value, ok := raw.(string)
		if !ok {
			return core.KindBrowseFacetAlt{}, false
		}
		facet.Values = append(facet.Values, value)
	}
	return facet, true
}
