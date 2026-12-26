package collections

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A catalogue filter is the SQL form of a spec's rules over catalog_titles
// (aliased t): it admits every catalogue title the rules could match, so a
// build reads those titles instead of the whole catalogue. The rules are
// still applied to every title read (rule.match), so a filter only has to
// be a superset; it is exact when it admits exactly the titles that match.
//
// A rule the catalogue tables cannot answer without a set resolved first
// (a watch provider, a title search, air dates) admits every title when
// that set is missing; it is "unbounded". Under match "all" the other rules still bound the read; under
// match "any" one unbounded rule reads the whole catalogue.
type catalogueFilter struct {
	where string
	args  []any
	// exact: the titles admitted are the titles that match.
	exact bool
	// bounded: the condition is narrower than the whole catalogue.
	bounded bool
}

var admitAll = catalogueFilter{where: "1=1"}

func filterFalse() catalogueFilter { return catalogueFilter{where: "1=0", exact: true, bounded: true} }

// catalogueRulesFilter combines the rules and exclusions of one spec.
// ec supplies sets resolved before evaluation (title searches, providers,
// air dates); a nil ec, or a rule whose set is missing, leaves that rule
// unbounded.
func catalogueRulesFilter(d store.Dialect, rules, excludes []*rule, match string, ec *evalCtx) catalogueFilter {
	out := admitAll
	if len(rules) > 0 {
		parts := make([]catalogueFilter, len(rules))
		for i, r := range rules {
			parts[i] = catalogueRuleFilter(d, r, ec)
		}
		if match == MatchAny {
			out = anyOf(parts)
		} else {
			out = allOf(parts)
		}
	}
	// An exclusion can only narrow the read when its condition is exact:
	// NOT of a superset would drop titles that match.
	var nots []catalogueFilter
	for _, x := range excludes {
		f := catalogueRuleFilter(d, x, ec)
		if f.exact && f.bounded {
			nots = append(nots, catalogueFilter{where: "NOT (" + f.where + ")", args: f.args, exact: true, bounded: true})
		} else {
			// The exclusion is still applied to every title read.
			nots = append(nots, catalogueFilter{where: "1=1", exact: false})
		}
	}
	if len(nots) > 0 {
		out = allOf(append([]catalogueFilter{out}, nots...))
	}
	return out
}

func allOf(parts []catalogueFilter) catalogueFilter {
	out := catalogueFilter{exact: true}
	var where []string
	for _, p := range parts {
		out.exact = out.exact && p.exact
		if !p.bounded {
			continue
		}
		out.bounded = true
		where = append(where, "("+p.where+")")
		out.args = append(out.args, p.args...)
	}
	if len(where) == 0 {
		return catalogueFilter{where: "1=1", exact: out.exact}
	}
	out.where = strings.Join(where, " AND ")
	return out
}

func anyOf(parts []catalogueFilter) catalogueFilter {
	out := catalogueFilter{exact: true, bounded: true}
	var where []string
	for _, p := range parts {
		if !p.bounded {
			return catalogueFilter{where: "1=1", exact: p.exact && allExact(parts)}
		}
		out.exact = out.exact && p.exact
		where = append(where, "("+p.where+")")
		out.args = append(out.args, p.args...)
	}
	if len(where) == 0 {
		return filterFalse()
	}
	out.where = strings.Join(where, " OR ")
	return out
}

func allExact(parts []catalogueFilter) bool {
	for _, p := range parts {
		if !p.exact {
			return false
		}
	}
	return true
}

// catalogueRuleFilter is the condition for one rule.
func catalogueRuleFilter(d store.Dialect, r *rule, ec *evalCtx) catalogueFilter {
	if r.field == "group" {
		parts := make([]catalogueFilter, len(r.children))
		for i, child := range r.children {
			parts[i] = catalogueRuleFilter(d, child, ec)
		}
		return allOf(parts)
	}
	switch r.class {
	case classTitleText:
		if ec == nil || ec.titleMatches == nil {
			return admitAll
		}
		return keySetFilter(ec.titleMatches[r.text], false)
	case classTitle:
		return titleFilter(r)
	case classTags:
		return tagFilter(d, r)
	case classRefs:
		return refFilter(d, r, ec)
	case classNumber:
		return numberFilter(r)
	case classDate:
		return dateFilter(r, ec)
	case classBool:
		// Builds have no viewer: personal rules admit every title then and
		// are applied when serving.
		return catalogueFilter{where: "1=1", exact: ec == nil || ec.status == nil}
	}
	return admitAll
}

// keySetFilter admits the titles in set; negate admits the others.
func keySetFilter(set map[core.RatingKey]bool, negate bool) catalogueFilter {
	if len(set) == 0 {
		if negate {
			return catalogueFilter{where: "1=1", exact: true}
		}
		return filterFalse()
	}
	keys := make([]int64, 0, len(set))
	for k := range set {
		keys = append(keys, int64(k))
	}
	slices.Sort(keys)
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	in := "t.key IN (" + store.Placeholders(len(args)) + ")"
	if negate {
		return catalogueFilter{where: "NOT " + in, args: args, exact: true, bounded: true}
	}
	return catalogueFilter{where: in, args: args, exact: true, bounded: true}
}

// titleFilter: hand-picked titles name catalogue titles by rating key.
// A plugin item reference never names a catalogue title.
func titleFilter(r *rule) catalogueFilter {
	set := map[core.RatingKey]bool{}
	for _, tag := range r.tags {
		if n, err := strconv.ParseInt(tag, 10, 64); err == nil && strconv.FormatInt(n, 10) == tag {
			set[core.RatingKey(n)] = true
		}
	}
	switch r.op {
	case "is":
		// Every tag must name the title: at most one distinct key does.
		if len(set) != 1 || len(set) != len(uniqueTags(r.tags)) {
			return filterFalse()
		}
		return keySetFilter(set, false)
	case "in":
		return keySetFilter(set, false)
	case "isNot", "notIn":
		return keySetFilter(set, true)
	}
	return filterFalse()
}

func uniqueTags(tags []string) map[string]bool {
	out := make(map[string]bool, len(tags))
	for _, t := range tags {
		out[t] = true
	}
	return out
}

// facetExists admits the titles with one of the folded values in a facet
// table. It is written as IN over the facet's keys, not a correlated
// EXISTS, so the facet's value index drives the read instead of a walk
// over every title.
func facetExists(d store.Dialect, table, col string, values []string) (string, []any) {
	pred, args := store.FoldShadowInSQL(d, "f."+col, "f."+col+"_fold", values)
	return "t.key IN (SELECT f.key FROM " + table + " f WHERE " + pred + ")", args
}

// setFilter applies a rule's operator to per-value conditions: is (all of),
// in (any of), isNot/notIn (none of).
func setFilter(op string, conds []catalogueFilter) catalogueFilter {
	switch op {
	case "is":
		if len(conds) == 0 {
			return filterFalse()
		}
		return allOf(conds)
	case "in":
		return anyOf(conds)
	case "isNot", "notIn":
		union := anyOf(conds)
		if !union.exact {
			return catalogueFilter{where: "1=1"}
		}
		if !union.bounded {
			// None of an always-true condition.
			return filterFalse()
		}
		return catalogueFilter{where: "NOT (" + union.where + ")", args: union.args, exact: true, bounded: true}
	}
	return filterFalse()
}

func tagFilter(d store.Dialect, r *rule) catalogueFilter {
	var conds []catalogueFilter
	for _, tag := range r.tags {
		switch r.field {
		case "genre":
			w, a := facetExists(d, "catalog_genres", "genre", []string{tag})
			conds = append(conds, catalogueFilter{where: w, args: a, exact: true, bounded: true})
		case "country":
			w, a := facetExists(d, "catalog_countries", "country", countrySpellings(tag))
			conds = append(conds, catalogueFilter{where: w, args: a, exact: true, bounded: true})
		case "language":
			conds = append(conds, languageFilter(d, tag))
		default:
			return ratingFilter(r)
		}
	}
	return setFilter(r.op, conds)
}

// ratingFilter reads a content rating rule's levels from the columns
// viewer visibility enforces. The catalogue stores enforcement_rating as
// the canonical "G" … "NC-17", "XXX" or "" (catalog.upsert and storeRating
// write contentrating.EffectiveEnforcement / EnforceRating), so a title's
// level is that rating's; with none, its displayed rating's, whose level
// is content_rating_rank (rows from before enforcement ratings were
// stored); else "XXX" when its keywords say adult, else unrated. Which
// levels the rule accepts is asked of the rule itself.
//
// Superset where the columns cannot say: a displayed rating the rank
// leaves at 0 (contentrating.LevelOf does not read "FR 16"; the rule's
// EnforceLevelOf does), and titles with no rating at all when the rule
// accepts unrated or "XXX" titles, since adult keywords decide those. The
// catalog_titles_rule_rating index serves each term.
func ratingFilter(r *rule) catalogueFilter {
	accepts := func(enforcement string) bool {
		return r.matchTags(&entry{erating: enforcement})
	}
	var levels, ranks []any
	for l := contentrating.AllAges; l <= contentrating.Adult; l++ {
		if accepts(l.Key()) {
			levels = append(levels, l.Key())
			ranks = append(ranks, int(l))
		}
	}
	if accepts(contentrating.UncertifiedAdult) {
		levels = append(levels, contentrating.UncertifiedAdult)
	}
	var parts []string
	var args []any
	if len(levels) > 0 {
		parts = append(parts, "t.enforcement_rating IN ("+store.Placeholders(len(levels))+")")
		args = append(args, levels...)
	}
	display := []string{"t.content_rating_rank=0 AND t.content_rating<>''"}
	if len(ranks) > 0 {
		display = append(display, "t.content_rating_rank IN ("+store.Placeholders(len(ranks))+")")
		args = append(args, ranks...)
	}
	if accepts(contentrating.UncertifiedAdult) || accepts("") {
		display = append(display, "t.content_rating_rank=0 AND t.content_rating=''")
	}
	for _, d := range display {
		parts = append(parts, "(t.enforcement_rating='' AND "+d+")")
	}
	return catalogueFilter{where: strings.Join(parts, " OR "), args: args, bounded: true}
}

// languageFilter matches a stored language (an ISO code) case-blind. A
// short ASCII code is matched by its every casing, so the browse language
// index serves it; anything else folds the column.
func languageFilter(d store.Dialect, tag string) catalogueFilter {
	if len(tag) > 0 && len(tag) <= 3 && store.IsASCII(tag) {
		var spellings []any
		for mask := 0; mask < 1<<len(tag); mask++ {
			b := []byte(tag)
			for i := range b {
				if mask&(1<<i) != 0 {
					b[i] = strings.ToUpper(string(b[i]))[0]
				}
			}
			if !slices.Contains(spellings, any(string(b))) {
				spellings = append(spellings, string(b))
			}
		}
		return catalogueFilter{where: "t.language IN (" + store.Placeholders(len(spellings)) + ")", args: spellings, exact: true, bounded: true}
	}
	w, a := store.FoldInSQL(d, "t.language", []string{tag})
	return catalogueFilter{where: w, args: a, exact: true, bounded: true}
}

// countrySpellings lists every stored spelling (lower-cased) that
// countryEqual accepts for want: want itself, its ISO code and the names
// that map to that code.
func countrySpellings(want string) []string {
	out := []string{want}
	code := countryCode(want)
	if code == "" {
		return out
	}
	seen := map[string]bool{want: true}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	add(strings.ToLower(code))
	for _, name := range countryNamesByCode[code] {
		add(name)
	}
	return out
}

// countryNamesByCode maps an ISO code to the lower-cased names that
// countryCode maps to it.
var countryNamesByCode = func() map[string][]string {
	out := map[string][]string{}
	for name, code := range countryCodesByName {
		out[code] = append(out[code], strings.ToLower(name))
	}
	return out
}()

func refFilter(d store.Dialect, r *rule, ec *evalCtx) catalogueFilter {
	if r.field == "watchProvider" {
		if ec == nil || ec.providers == nil {
			return admitAll
		}
		set := ec.providers[r]
		return keySetFilter(set, r.op == "isNot" || r.op == "notIn")
	}
	var conds []catalogueFilter
	for _, rf := range r.refs {
		switch r.field {
		case "person":
			conds = append(conds, personFilter(rf))
		case "keyword":
			if rf.Name == "" {
				conds = append(conds, filterFalse())
				continue
			}
			w, a := facetExists(d, "catalog_keywords", "keyword", []string{strings.ToLower(rf.Name)})
			conds = append(conds, catalogueFilter{where: w, args: a, exact: true, bounded: true})
		case "studio", "network":
			if rf.Name == "" {
				conds = append(conds, filterFalse())
				continue
			}
			w, a := facetExists(d, "catalog_studios", "studio", []string{strings.ToLower(rf.Name)})
			conds = append(conds, catalogueFilter{where: w, args: a, exact: true, bounded: true})
		case "collection":
			if rf.ID <= 0 {
				conds = append(conds, filterFalse())
				continue
			}
			conds = append(conds, catalogueFilter{where: "t.collection_id=?", args: []any{rf.ID}, exact: true, bounded: true})
		default:
			return admitAll
		}
	}
	return setFilter(r.op, conds)
}

// personFilter: catalogue titles carry their credits by TMDB person id (the
// mirror reads no credit names), so a person is found by id, or by the id a
// plugin person's name hashes to.
func personFilter(rf ref) catalogueFilter {
	id := rf.ID
	if id <= 0 && rf.Name != "" {
		id = core.PluginPersonID(rf.Name)
	}
	if id <= 0 {
		return filterFalse()
	}
	where, args := catalog.MirrorPersonPredicate(id, rf.Role)
	return catalogueFilter{where: where, args: args, exact: true, bounded: true}
}

// numberFilter mirrors numberOf and matchNumber. Integer columns compare
// with whole numbers so both backends bind the same types.
func numberFilter(r *rule) catalogueFilter {
	switch r.field {
	case "year":
		return yearFilter(r, false)
	case "decade":
		return yearFilter(r, true)
	case "rating":
		return realFilter(r, "t.rating")
	case "popularity":
		return realFilter(r, "t.popularity")
	case "votes":
		return intFilter(r, "t.vote_count", 1)
	case "runtime":
		// Minutes are whole: runtime_sec/60, known from 60 seconds.
		return intFilter(r, "t.runtime_sec", 60)
	}
	return admitAll
}

func realFilter(r *rule, col string) catalogueFilter {
	known := col + ">0"
	switch r.op {
	case "gte":
		return catalogueFilter{where: known + " AND " + col + ">=?", args: []any{r.nums[0]}, exact: true, bounded: true}
	case "lte":
		return catalogueFilter{where: known + " AND " + col + "<=?", args: []any{r.nums[0]}, exact: true, bounded: true}
	case "between":
		return catalogueFilter{where: known + " AND " + col + ">=? AND " + col + "<=?", args: []any{r.nums[0], r.nums[1]}, exact: true, bounded: true}
	case "is", "in":
		var parts []string
		var args []any
		for _, n := range r.nums {
			parts = append(parts, "("+col+">=? AND "+col+"<=?)")
			args = append(args, n-1e-9, n+1e-9)
		}
		if len(parts) == 0 {
			return filterFalse()
		}
		// The tolerance window is inclusive where matchNumber's is not.
		return catalogueFilter{where: known + " AND (" + strings.Join(parts, " OR ") + ")", args: args, bounded: true}
	case "isNot", "notIn":
		// Unknown values match no condition; the rest are kept.
		return catalogueFilter{where: known, bounded: true}
	}
	return filterFalse()
}

// intFilter compares an integer column holding value*unit, where the value
// a rule sees is col/unit rounded down and is known when positive.
func intFilter(r *rule, col string, unit int64) catalogueFilter {
	known := col + ">=" + strconv.FormatInt(unit, 10)
	// v >= x  ⇔  col >= ceil(x)*unit;  v <= x  ⇔  col < (floor(x)+1)*unit.
	atLeast := func(x float64) int64 { return clampInt(math.Ceil(x)) * unit }
	below := func(x float64) int64 { return (clampInt(math.Floor(x)) + 1) * unit }
	switch r.op {
	case "gte":
		return catalogueFilter{where: known + " AND " + col + ">=?", args: []any{atLeast(r.nums[0])}, exact: true, bounded: true}
	case "lte":
		return catalogueFilter{where: known + " AND " + col + "<?", args: []any{below(r.nums[0])}, exact: true, bounded: true}
	case "between":
		return catalogueFilter{where: known + " AND " + col + ">=? AND " + col + "<?", args: []any{atLeast(r.nums[0]), below(r.nums[1])}, exact: true, bounded: true}
	case "is", "in":
		var parts []string
		var args []any
		for _, n := range r.nums {
			if n != math.Trunc(n) {
				continue // a whole value never equals it
			}
			parts = append(parts, "("+col+">=? AND "+col+"<?)")
			args = append(args, clampInt(n)*unit, (clampInt(n)+1)*unit)
		}
		if len(parts) == 0 {
			return filterFalse()
		}
		return catalogueFilter{where: known + " AND (" + strings.Join(parts, " OR ") + ")", args: args, exact: true, bounded: true}
	case "isNot", "notIn":
		return catalogueFilter{where: known, bounded: true}
	}
	return filterFalse()
}

func clampInt(x float64) int64 {
	const lim = 1 << 52
	return int64(max(-lim, min(lim, x)))
}

// yearFilter: an entry's year is t.year, or the release year when t.year
// is 0, so a title with no year but a release date is always read (the
// rule decides). decade compares year/10*10.
func yearFilter(r *rule, decade bool) catalogueFilter {
	const derived = "(t.year=0 AND t.released_ts<>0)"
	lo := func(x float64) int64 { // smallest year whose value >= x
		if decade {
			return clampInt(math.Ceil(x/10)) * 10
		}
		return clampInt(math.Ceil(x))
	}
	hi := func(x float64) int64 { // largest year whose value <= x
		if decade {
			return clampInt(math.Floor(x/10))*10 + 9
		}
		return clampInt(math.Floor(x))
	}
	with := func(cond string, args ...any) catalogueFilter {
		return catalogueFilter{where: "(t.year<>0 AND " + cond + ") OR " + derived, args: args, bounded: true}
	}
	switch r.op {
	case "gte":
		return with("t.year>=?", lo(r.nums[0]))
	case "lte":
		return with("t.year<=?", hi(r.nums[0]))
	case "between":
		return with("t.year>=? AND t.year<=?", lo(r.nums[0]), hi(r.nums[1]))
	case "is", "in":
		var parts []string
		var args []any
		for _, n := range r.nums {
			if n != math.Trunc(n) || decade && math.Mod(n, 10) != 0 {
				continue
			}
			parts = append(parts, "(t.year>=? AND t.year<=?)")
			args = append(args, lo(n), hi(n))
		}
		if len(parts) == 0 {
			return catalogueFilter{where: derived, bounded: true}
		}
		return with("("+strings.Join(parts, " OR ")+")", args...)
	case "isNot", "notIn":
		// Unknown years pass; most titles do.
		return catalogueFilter{where: "1=1"}
	}
	return filterFalse()
}

// dateFilter mirrors the date rules over the stored instants: released is
// released_ts, addedAt/etherAdded the catalogue's added_at. The bounds are
// widened by a second; the rule decides at the edges.
func dateFilter(r *rule, ec *evalCtx) catalogueFilter {
	if r.airDateRule() {
		if ec != nil && ec.airMatches != nil && ec.airMatches[r] != nil {
			return keySetFilter(ec.airMatches[r], false)
		}
		return catalogueFilter{where: "t.type='show'", bounded: true}
	}
	if ec == nil {
		return admitAll
	}
	// The window [lo, hi] in Unix seconds, widened by a second.
	lo, hi := int64(math.MinInt64), int64(math.MaxInt64)
	if r.op == "within" {
		lo, hi = ec.now.Add(-r.within).Unix()-1, ec.now.Unix()+1
	} else {
		if r.from.set {
			lo = r.from.at(ec.now).Unix() - 1
		}
		if r.to.set {
			hi = r.to.at(ec.now).Add(time.Second).Unix()
		}
	}
	switch r.field {
	case "released":
		w, a := catalog.MirrorReleasedPredicate(lo, hi)
		return catalogueFilter{where: w, args: a, bounded: true}
	case "addedAt", "etherAdded":
		w, a := catalog.MirrorAddedPredicate(lo, hi)
		return catalogueFilter{where: w, args: a, bounded: true}
	case "displayAddedAt":
		// The date added a viewer sees is never in the future: a movie's
		// release, or a show's latest aired episode, else its premiere.
		// A show with an episode in the window is read; the rule decides
		// whether that episode is its latest.
		w, a := catalog.MirrorDisplayAddedPredicate(lo, min(hi, ec.now.Unix()+1))
		return catalogueFilter{where: w, args: a, bounded: true}
	}
	return admitAll
}
