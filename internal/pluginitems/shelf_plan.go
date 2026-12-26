package pluginitems

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// A change to how shelf rows are derived from an item bumps this. Stored
// rows then differ from the rows a writer wants, and the next pass replaces
// them one chunk at a time.
const shelfRowFormat = 1

// A facet read merges one index range per value. Past this many values the
// exact predicate is the better plan.
const shelfListSeeks = 16

// A shelf plan says which levels of a library have entries and which posting
// lists an item's values go on. It follows from the kind's declaration, and
// for a number facet from the spread of its values. It does not depend on
// any viewer or policy.
type shelfPlan struct {
	Format int         `json:"format"`
	Root   string      `json:"root"`
	Levels []string    `json:"levels,omitempty"` // nil: every level
	Lists  []shelfList `json:"lists,omitempty"`
}

// A posting list holds one row per item and value, in one order.
//
//   - A text list has a row for each value of a text field, newest first.
//   - A number list has a row for each bucket a number falls in, newest
//     first. Buckets keep the order of the numbers, so a range of numbers is
//     a short run of buckets.
//   - A declared list has a row for each item a declared shelf's filter
//     matches, in that shelf's order.
type shelfList struct {
	Key       string   `json:"key"`
	Levels    []string `json:"levels"`
	Field     string   `json:"field,omitempty"`
	Source    string   `json:"source,omitempty"` // text, int, real, year or rating
	Bucket    string   `json:"bucket,omitempty"` // exact, step, year, decade or duration
	Step      int64    `json:"step,omitempty"`
	Column    string   `json:"column,omitempty"` // a declared list's order column
	Ord       int      `json:"ord"`
	Scope     string   `json:"scope,omitempty"`
	Predicate string   `json:"predicate,omitempty"`
	Args      []any    `json:"args,omitempty"`
	// Since is the library epoch the list joined the plan at. A list is
	// complete once a pass that began at or after it has finished.
	Since int64 `json:"since"`
}

func (p shelfPlan) hash() string {
	lists := slices.Clone(p.Lists)
	for i := range lists {
		lists[i].Since = 0
	}
	p.Lists = lists
	raw, _ := json.Marshal(p)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (p shelfPlan) encode() string {
	raw, _ := json.Marshal(p)
	return string(raw)
}

func decodeShelfPlan(raw string) (shelfPlan, error) {
	var p shelfPlan
	if raw == "" {
		return p, nil
	}
	dec := json.NewDecoder(bytes.NewBufferString(raw))
	dec.UseNumber()
	if err := dec.Decode(&p); err != nil {
		return p, err
	}
	for i := range p.Lists {
		if err := shelfSQLNumbers(p.Lists[i].Args); err != nil {
			return p, err
		}
	}
	return p, nil
}

func (p shelfPlan) indexes(level string) bool {
	return p.Levels == nil || slices.Contains(p.Levels, level)
}

func (p shelfPlan) covers(levels []string) bool {
	for _, level := range levels {
		if !p.indexes(level) {
			return false
		}
	}
	return true
}

// fields names the item fields the plan's lists read.
func (p shelfPlan) fields() []string {
	var fields []string
	for _, list := range p.Lists {
		if list.Field != "" && (list.Source == "text" || list.Source == "int" || list.Source == "real") &&
			!slices.Contains(fields, list.Field) {
			fields = append(fields, list.Field)
		}
	}
	return fields
}

func (l shelfList) covers(levels []string) bool {
	for _, level := range levels {
		if !slices.Contains(l.Levels, level) {
			return false
		}
	}
	return true
}

func floorDiv(v, step int64) int64 {
	q := v / step
	if v%step != 0 && v < 0 {
		q--
	}
	return q
}

// intBucket is the posting value of a whole number on a number list.
func (l shelfList) intBucket(v int64) (int64, bool) {
	switch l.Bucket {
	case "exact":
		return v, true
	case "step":
		return floorDiv(v, max(l.Step, 1)), true
	case "year":
		if v == 0 {
			return 0, false
		}
		return int64(time.Unix(v, 0).UTC().Year()), true
	case "decade":
		if l.Source == "year" {
			return floorDiv(v, 10) * 10, true
		}
		if v == 0 {
			return 0, false
		}
		return int64(time.Unix(v, 0).UTC().Year()/10) * 10, true
	case "duration":
		for i, b := range libraryfilter.DurationBucketDefs {
			if v >= b.Min && v <= b.Max {
				return int64(i), true
			}
		}
	}
	return 0, false
}

// realBucket is the posting value of a fraction on a number list.
func (l shelfList) realBucket(v float64) (int64, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	if l.Bucket == "step" {
		q := math.Floor(v / float64(max(l.Step, 1)))
		if q < math.MinInt64/2 || q > math.MaxInt64/2 {
			return 0, false
		}
		return int64(q), true
	}
	return facetFloatKey(v), true
}

// The order a posting index keeps, and whether an entry index keeps it too.
func shelfOrder(column string, desc bool) (ord int, entry bool) {
	switch column {
	case "released":
		if desc {
			return 0, true
		}
		return 1, false
	case "added_at":
		if desc {
			return 3, true
		}
		return 2, false
	case "rating":
		if desc {
			return 5, true
		}
		return 4, false
	case "sort_title":
		if desc {
			return 7, false
		}
		return 6, false
	case "track_order":
		// Both directions break ties in their own direction, so one index
		// read forwards or backwards serves both.
		return 6, false
	default: // year, idx
		if desc {
			return 3, false
		}
		return 2, false
	}
}

// shelfCollectionOrd is the posting order a collection member's row goes in
// for a list a library keeps in ord. A collection view breaks ties in the
// direction of its order, except by release date, so its descending orders
// are the ascending indexes read backwards.
func shelfCollectionOrd(ord int) int {
	switch ord {
	case 3, 5, 7:
		return ord - 1
	}
	return ord
}

// shelfOrderKey names the posting column that carries an order.
func shelfOrderKey(column string) string {
	switch column {
	case "released":
		return "released"
	case "rating":
		return "r"
	case "sort_title", "track_order":
		return "t"
	default:
		return "n"
	}
}

type shelfScopeKey struct {
	key, predicate string
	args           []any
	clauses        []browseFacetClause
	tab            bool // a tab filter is part of the scope
}

// shelfScope reduces a query's facet filters and tab rules to one predicate
// and its identity. A declared shelf and the browse that reads it compile
// the same filters, so they arrive at the same key.
func shelfScope(decl plugins.MediaKindMeta, d store.Dialect, q BrowseQuery) (shelfScopeKey, bool) {
	types := make(map[string]string, len(decl.Fields))
	for _, field := range decl.Fields {
		types[field.Key] = field.Type
	}
	clauses, impossible := collectBrowseFieldClauses(q, types, declaredPeopleFields(decl))
	if impossible {
		return shelfScopeKey{}, false
	}
	var where strings.Builder
	var args []any
	for _, clause := range clauses {
		appendBrowseClauseSQL(&where, &args, clause, types, d == store.Postgres)
	}
	tab, bind := compiledKindPolicySQL(decl, q.TabPolicy.PluginShelfStatic(), d, false, 0)
	if tab != "1=1" {
		where.WriteString(" AND (" + tab + ")")
		args = append(args, bind...)
	}
	if where.Len() == 0 {
		return shelfScopeKey{}, true
	}
	predicate := strings.TrimPrefix(where.String(), " AND ")
	encoded, _ := json.Marshal(args)
	sum := sha256.Sum256(append([]byte(predicate+"\x00"), encoded...))
	return shelfScopeKey{hex.EncodeToString(sum[:]), predicate, args, clauses, tab != "1=1"}, true
}

// Browse accepts a facet filter on a declared field, a date field's decade
// and the item's own year, decade, release date and rating.
func shelfFilterableFacets(decl plugins.MediaKindMeta, facets map[string][]string) map[string][]string {
	filterable := map[string]bool{"year": true, "decade": true, "released": true, "rating": true}
	for _, field := range decl.Fields {
		filterable[field.Key] = true
		if field.Type == "date" {
			filterable[field.Key+"-decade"] = true
		}
	}
	var out map[string][]string
	for key, values := range facets {
		if !filterable[key] || len(values) == 0 {
			continue
		}
		if out == nil {
			out = make(map[string][]string, len(facets))
		}
		out[key] = values
	}
	return out
}

func declaredShelfLists(decl plugins.MediaKindMeta, d store.Dialect, shelf plugins.KindLibraryShelf, level string) []shelfList {
	var columns []string
	switch shelf.EffectiveSort() {
	case "title":
		columns = []string{"sort_title"}
	case "added":
		columns = []string{"added_at"}
	case "year":
		columns = []string{"year"}
	case "rating":
		columns = []string{"rating"}
	case "index":
		// A music library orders by track position and any other by index.
		// Which one applies is the library's choice, not the kind's.
		columns = []string{"idx", "track_order"}
	case "lastViewed", "last_viewed", "lastviewed":
		return nil
	default:
		columns = []string{"released"}
	}
	q := BrowseQuery{Facets: shelfFilterableFacets(decl, shelf.EffectiveFilters())}
	if filter := shelf.EffectiveTabFilter(); filter != nil {
		specs, fallback := filter.ToPolicy("")
		policy, err := compileKindPolicy(decl, specs, fallback)
		if err != nil {
			return nil // Browse reports the invalid filter.
		}
		q.TabPolicy = policy
	}
	scope, ok := shelfScope(decl, d, q)
	if !ok {
		return nil
	}
	desc := shelf.EffectiveDirection() != "asc"
	var lists []shelfList
	for _, column := range columns {
		ord, entry := shelfOrder(column, desc)
		if scope.key == "" && entry {
			continue // the entries already keep this order
		}
		sum := sha256.Sum256([]byte(scope.key + "\x00" + column + "\x00" + strconv.Itoa(ord) + "\x00" + level))
		lists = append(lists, shelfList{
			Key: "l:" + hex.EncodeToString(sum[:8]), Levels: []string{level}, Column: column, Ord: ord,
			Scope: scope.key, Predicate: scope.predicate, Args: scope.args,
		})
	}
	return lists
}

// shelfAutoFacets lists the facets a library offers, in the order its
// automatic shelves take them, with the type its pickers show.
func shelfAutoFacets(decl plugins.MediaKindMeta) (keys, views []string) {
	types := make(map[string]string, len(decl.Fields))
	for _, field := range decl.Fields {
		types[field.Key] = field.Type
	}
	add := func(key string) {
		if key == "" || slices.Contains(keys, key) {
			return
		}
		view := ""
		if fieldType, declared := types[key]; declared {
			switch fieldType {
			case "enum", "bool":
				view = "enum"
			case "people":
				view = "people"
			case "int", "float":
				view = "int"
			case "date", "duration":
				view = fieldType
			default:
				view = "strings"
			}
		} else if base, ok := libraryfilter.SplitDateDecadeFacet(key); ok && types[base] == "date" {
			view = "date"
		} else {
			switch key {
			case "year", "decade", "rating":
				view = "int"
			case "released":
				view = "date"
			default:
				return
			}
		}
		keys, views = append(keys, key), append(views, view)
	}
	for _, key := range decl.Browse.Facets {
		add(key)
	}
	for _, tab := range decl.Library.EffectiveTabs() {
		add(tab.Facet)
	}
	return keys, views
}

// shelfFacetList builds the list that serves a facet's shelves, if a list
// can serve them. People are left to the exact predicate: a person's credits
// are already a short posting, and a list would add a row per credit.
func shelfFacetList(ctx context.Context, q queryer, lib core.LibraryID, decl plugins.MediaKindMeta, root, key string) (shelfList, bool, error) {
	types := make(map[string]string, len(decl.Fields))
	for _, field := range decl.Fields {
		types[field.Key] = field.Type
	}
	list := shelfList{Levels: []string{root}, Field: key}
	tally := facetNumberTally{lib: lib, level: root}
	base, dateDecade := libraryfilter.SplitDateDecadeFacet(key)
	switch {
	case dateDecade && types[base] == "date":
		list.Field, list.Source, list.Bucket = base, "int", "decade"
	case key == "year":
		list.Field, list.Source, tally.kind = "", "year", "year"
	case key == "rating":
		list.Field, list.Source, tally.kind = "", "rating", "rating"
	case key == "released":
		return shelfList{}, false, nil // a range of the entry order
	case key == "decade" && types[key] == "":
		list.Field, list.Source, list.Bucket = "", "year", "decade"
	default:
		switch types[key] {
		case "people":
			return shelfList{}, false, nil
		case "int":
			list.Source, tally.kind, tally.field = "int", "int", key
		case "float":
			list.Source, tally.kind, tally.field = "real", "float", key
		case "date":
			list.Source, list.Bucket = "int", "year"
		case "duration":
			list.Source, list.Bucket = "int", "duration"
		default:
			list.Source = "text"
			list.Key = "v:" + key
			return list, true, nil
		}
	}
	if tally.kind != "" {
		var err error
		list.Bucket, list.Step, err = shelfNumberSpread(ctx, q, tally)
		if err != nil {
			return shelfList{}, false, err
		}
	}
	list.Key = fmt.Sprintf("n:%s:%s:%s:%d", key, list.Source, list.Bucket, list.Step)
	return list, true, nil
}

// shelfNumberSpread picks the buckets the facet's own shelves ask for: its
// values while they are few, and otherwise the ranges its pickers show.
func shelfNumberSpread(ctx context.Context, q queryer, t facetNumberTally) (string, int64, error) {
	const exact = 51
	rows, err := t.page(ctx, q, "bucket ASC", nil, 0, exact)
	if err != nil || len(rows) < exact {
		return "exact", 0, err
	}
	maximum, err := t.page(ctx, q, "bucket DESC", nil, 0, 1)
	if err != nil || len(maximum) == 0 {
		return "exact", 0, err
	}
	lo, hi := rows[0].key, maximum[0].key
	if t.kind == "float" || t.kind == "rating" {
		const exactIntegerLimit = 1 << 52
		low, high := facetKeyFloat(lo), facetKeyFloat(hi)
		if low < -exactIntegerLimit || high > exactIntegerLimit {
			return "exact", 0, nil
		}
		return "step", niceIntBucketStep(int64(math.Floor(low)), int64(math.Ceil(high)), 10), nil
	}
	return "step", niceIntBucketStep(lo, hi, 10), nil
}

// shelfExpectedPlan derives the plan a library should have now.
func shelfExpectedPlan(ctx context.Context, q queryer, d store.Dialect, lib core.LibraryID, decl plugins.MediaKindMeta) (shelfPlan, error) {
	plan := shelfPlan{Format: shelfRowFormat}
	known := make(map[string]bool, len(decl.Levels))
	if len(decl.Levels) > 0 {
		plan.Root = decl.Levels[0].Key
		plan.Levels = []string{plan.Root}
		for _, level := range decl.Levels {
			known[level.Key] = true
			if level.Role == core.RolePlaylist && !slices.Contains(plan.Levels, level.Key) {
				plan.Levels = append(plan.Levels, level.Key)
			}
		}
	}
	shelves := slices.Clone(decl.Library.Shelves)
	for _, tab := range decl.Library.Tabs {
		if tab.Kind == "recommended" {
			shelves = append(shelves, tab.Shelves...)
		}
	}
	seen := make(map[string]bool)
	add := func(list shelfList) {
		if !seen[list.Key] {
			seen[list.Key] = true
			plan.Lists = append(plan.Lists, list)
		}
	}
	for _, shelf := range shelves {
		level := shelf.Level
		if level == "" {
			level = plan.Root
		}
		if len(decl.Levels) == 0 && level != "" || len(decl.Levels) > 0 && !known[level] {
			continue // Browse reports the unknown level.
		}
		if plan.Levels != nil && !slices.Contains(plan.Levels, level) {
			plan.Levels = append(plan.Levels, level)
		}
		for _, list := range declaredShelfLists(decl, d, shelf, level) {
			add(list)
		}
	}
	// A library without shelves of its own gets a few from its first facet
	// and a few from its next text facet.
	if len(decl.Library.Shelves) == 0 {
		keys, views := shelfAutoFacets(decl)
		for i, key := range keys {
			if i > 0 && views[i] != "strings" {
				continue
			}
			list, ok, err := shelfFacetList(ctx, q, lib, decl, plan.Root, key)
			if err != nil {
				return shelfPlan{}, err
			}
			if ok {
				add(list)
			}
			if i > 0 {
				break
			}
		}
	}
	slices.Sort(plan.Levels)
	slices.SortFunc(plan.Lists, func(a, b shelfList) int { return strings.Compare(a.Key, b.Key) })
	return plan, nil
}
