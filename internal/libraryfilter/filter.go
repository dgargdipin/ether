// Package libraryfilter evaluates owner catalogue visibility rules without
// network access. The same compiled conditions drive local previews and every
// client. Rules run top to bottom and the first match wins. An empty action
// is hide, and an empty default is show, so a saved exclusion list hides the
// same titles as before.
package libraryfilter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/braedonsaunders/ether/internal/store"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

type condition struct {
	predicateMatch func(context.Context, *core.Title) bool
	libraryID      core.LibraryID

	children      []condition
	predicate     *core.Filter
	predicateSQL  string
	predicateArgs []any

	field, op    string
	allCountries bool
	values       []string
	nums         []float64
	keys         []core.RatingKey
	keySet       map[core.RatingKey]struct{}
	// levels are a content-rating rule's age levels. Unrated is the explicit
	// "Not rated" choice. gte and lte hold exactly one rated level.
	levels []contentrating.Level
}
type rule struct {
	name               string
	action, typ, match string
	discovery          bool // hide from discovery only; search ignores it
	libraryOnly        bool // hide only in the built-in library that owns the rule
	rules              []condition
}
type Filter struct {
	pluginCatalogueSQL     string
	pluginCatalogueArgs    []any
	pluginCataloguePreview bool
	pluginDiscoverySQL     string
	dialect                store.Dialect
	probe                  bool
	rules                  []rule
	seasonRules            []seasonRule // core.RuleMediaSeason groups, evaluated on child rows
	movieFallback          string       // show or hide
	showFallback           string       // show or hide
}

// ForDialect returns a shallow copy of f that emits SQL for d (PostgreSQL uses
// built-in Unicode LOWER(); SQLite guards non-ASCII needles with unicode_lower).
func (f *Filter) ForDialect(d store.Dialect) *Filter {
	if f == nil || f.dialect == d {
		return f
	}
	out := *f
	out.dialect = d
	return &out
}

// ForProbe returns a shallow copy of f that emits correlated EXISTS facet
// predicates with LIMIT 1 OFFSET 0 so PostgreSQL probes each candidate key by
// primary key instead of building hashed SubPlans over full facet tables.
func (f *Filter) ForProbe() *Filter {
	if f == nil || f.probe {
		return f
	}
	out := *f
	out.probe = true
	return &out
}

// CompilePolicy compiles ordered rules. fallback is "show" or "hide" for
// titles that match nothing; empty means show.
func CompilePolicy(specs []core.LibraryExclusion, fallback string) (*Filter, error) {
	return compilePolicy(specs, fallback, nil, false)
}

// BrowseCompiler validates a kind's field and compiles its indexed predicate.
type BrowseCompiler func(string, json.RawMessage) (string, []any, error)

func compilePolicy(specs []core.LibraryExclusion, fallback string, browse BrowseCompiler, plugin bool) (*Filter, error) {
	switch fallback {
	case "", "show":
		fallback = "show"
	case "hide":
	default:
		return nil, fmt.Errorf("visibility default must be show or hide")
	}
	if len(specs) > 34 {
		return nil, fmt.Errorf("at most 34 visibility rules")
	}
	f := &Filter{movieFallback: fallback, showFallback: fallback}
	for i, s := range core.NormalizeLibraryRules(specs) {
		// A name is optional. The owner UI labels a rule from its conditions.
		name := strings.TrimSpace(s.Name)
		if len(name) > 120 {
			return nil, fmt.Errorf("group %d name must be at most 120 characters", i+1)
		}
		action := s.Action
		if action == "" {
			action = "hide"
		}
		if action != "show" && action != "hide" {
			return nil, fmt.Errorf("group %d: action must be show or hide", i+1)
		}
		if s.MediaType == core.RuleMediaSeason {
			sg, err := compileSeasonGroup(i, s, action, plugin)
			if err != nil {
				return nil, err
			}
			f.seasonRules = append(f.seasonRules, sg)
			continue
		}
		if s.MediaType != "movie" && s.MediaType != "show" && s.MediaType != "mixed" {
			return nil, fmt.Errorf("group %d: choose movies, shows or both", i+1)
		}
		if s.Match != "all" && s.Match != "any" {
			return nil, fmt.Errorf("group %d: match must be all or any", i+1)
		}
		if len(s.Rules) == 0 || len(s.Rules) > 64 {
			return nil, fmt.Errorf("group %d needs 1–64 conditions", i+1)
		}
		g := rule{name: name, action: action, typ: s.MediaType, match: s.Match}
		switch s.Scope {
		case "", core.VisibilityEverywhere:
		case core.VisibilityDiscovery:
			if action != "hide" {
				return nil, fmt.Errorf("group %d: only hide rules can be limited to browsing", i+1)
			}
			g.discovery = true
		case core.VisibilityLibrary:
			if action != "hide" {
				return nil, fmt.Errorf("group %d: only hide rules can be limited to this library", i+1)
			}
			g.libraryOnly = true
		default:
			return nil, fmt.Errorf("group %d: scope must be everywhere, discovery or library", i+1)
		}
		for _, r := range s.Rules {
			c, err := compileConditionDepth(r, 0, browse, plugin)
			if err != nil {
				return nil, fmt.Errorf("rule %d (%s): %w", i+1, name, err)
			}
			c.allCountries = action == "hide" && c.field == "country" && (c.op == "in" || c.op == "is")
			g.rules = append(g.rules, c)
		}
		f.rules = append(f.rules, g)
	}
	return f, nil
}

// CompileLibraryPolicies compiles the canonical Movies (library 1) and TV Shows
// (library 2) policies into a single Filter used across all client protocols
// and the console. Each library may independently hold up to 32 rules and its
// own default visibility ("show" or "hide").
func CompileLibraryPolicies(movies []core.LibraryExclusion, movieFallback string, shows []core.LibraryExclusion, showFallback string) (*Filter, error) {
	mSpecs := make([]core.LibraryExclusion, len(movies))
	for i, r := range movies {
		if !core.IsSeasonRule(r) {
			r.MediaType = string(core.TypeMovie)
		}
		mSpecs[i] = r
	}
	mf, err := CompilePolicy(mSpecs, movieFallback)
	if err != nil {
		return nil, fmt.Errorf("movies rules: %w", err)
	}
	sSpecs := make([]core.LibraryExclusion, len(shows))
	for i, r := range shows {
		if !core.IsSeasonRule(r) {
			r.MediaType = string(core.TypeShow)
		}
		sSpecs[i] = r
	}
	sf, err := CompilePolicy(sSpecs, showFallback)
	if err != nil {
		return nil, fmt.Errorf("shows rules: %w", err)
	}
	keepCanonical := func(rules []rule, fallback string) []rule {
		out := make([]rule, 0, len(rules))
		for _, g := range rules {
			if !g.libraryOnly {
				out = append(out, g)
			}
		}
		if fallback != "hide" {
			for len(out) > 0 && out[len(out)-1].action == "show" {
				out = out[:len(out)-1]
			}
		}
		return out
	}
	f := &Filter{
		movieFallback: mf.movieFallback,
		showFallback:  sf.showFallback,
		rules:         make([]rule, 0, len(mf.rules)+len(sf.rules)),
		seasonRules:   sf.seasonRules,
	}
	f.rules = append(f.rules, keepCanonical(mf.rules, mf.movieFallback)...)
	f.rules = append(f.rules, keepCanonical(sf.rules, sf.showFallback)...)
	return f, nil
}

// RuleName returns the optional owner name of compiled rule index, or "".
func (f *Filter) RuleName(index int) string {
	if f == nil || index < 0 || index >= len(f.rules) {
		return ""
	}
	return f.rules[index].name
}

func compileConditionDepth(r core.CollectionRule, depth int, browse BrowseCompiler, plugin bool) (condition, error) {
	if depth > 8 {
		return condition{}, fmt.Errorf("rule groups may nest at most eight levels")
	}
	if r.Field == "group" {
		if r.Op != "is" && r.Op != "in" && r.Op != "isNot" {
			return condition{}, fmt.Errorf("invalid rule group")
		}
		var specs []core.CollectionRule
		if err := json.Unmarshal(r.Value, &specs); err != nil {
			return condition{}, err
		}
		if len(specs) > 64 {
			return condition{}, fmt.Errorf("too many conditions")
		}
		c := condition{field: r.Field, op: r.Op}
		for _, s := range specs {
			child, err := compileConditionDepth(s, depth+1, browse, plugin)
			if err != nil {
				return condition{}, err
			}
			c.children = append(c.children, child)
		}
		return c, nil
	}
	if r.Field == core.RuleFieldLibrary && !plugin {
		var id core.LibraryID
		if (r.Op != "is" && r.Op != "isNot") || json.Unmarshal(r.Value, &id) != nil || id <= 0 {
			return condition{}, fmt.Errorf("choose a library and either is or is not")
		}
		return condition{field: r.Field, op: r.Op, libraryID: id}, nil
	}
	if strings.HasPrefix(r.Field, "browse:") || r.Field == "viewer" {
		if r.Op != "is" && r.Op != "isNot" {
			return condition{}, fmt.Errorf("invalid browse comparison")
		}
		var f core.Filter
		if r.Field == "viewer" {
			var g core.FilterGroup
			dec := json.NewDecoder(bytes.NewReader(r.Value))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&g); err != nil {
				return condition{}, err
			}
			if g.Filter != nil || len(g.Children) > 0 {
				return condition{}, fmt.Errorf("viewer conditions only describe activity")
			}
			if g.LastViewedAfter < 0 || g.LastViewedBefore < 0 {
				return condition{}, fmt.Errorf("viewer timestamp bounds must be non-negative")
			}
			if g.RatingAtLeast != nil {
				if !plugin {
					return condition{}, fmt.Errorf("ratingAtLeast is only available for plugin sources")
				}
				if *g.RatingAtLeast <= 0 || *g.RatingAtLeast > 10 {
					return condition{}, fmt.Errorf("ratingAtLeast must be greater than 0 and at most 10")
				}
			}
			if !viewerGroupHasCondition(&g) {
				return condition{}, fmt.Errorf("viewer condition needs at least one activity filter")
			}
			if g.StateField != "" {
				if !validViewerStateOperator(g.StateOperator) {
					return condition{}, fmt.Errorf("invalid viewer state operator %q", g.StateOperator)
				}
			}
			g.Operator = "and"
			f.Group = &g
		} else {
			key := strings.TrimPrefix(r.Field, "browse:")
			if browse != nil {
				q, args, err := browse(key, r.Value)
				if err != nil {
					return condition{}, err
				}
				return condition{field: r.Field, op: r.Op, predicate: &f, predicateSQL: q, predicateArgs: args}, nil
			}
			valid := false
			typ := reflect.TypeOf(f)
			for i := 0; i < typ.NumField(); i++ {
				tag := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]
				if tag != "-" && tag != "" && tag != "group" && tag != "catalogueSources" && tag == key {
					valid = true
				}
			}
			if !valid {
				return condition{}, fmt.Errorf("unknown browse condition %q", key)
			}
			data, _ := json.Marshal(map[string]json.RawMessage{key: r.Value})
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&f); err != nil {
				return condition{}, err
			}
		}
		f.Type = core.MediaType(core.NormalizeRuleMediaType(string(f.Type)))
		if f.Type != "" && f.Type != core.TypeMovie && f.Type != core.TypeShow {
			return condition{}, fmt.Errorf("unsupported media type %q", f.Type)
		}
		return condition{field: r.Field, op: r.Op, predicate: &f}, nil
	}
	if r.Field == core.RuleFieldTag {
		return compileTag(r, plugin)
	}
	field := r.Field
	if field == "network" {
		field = "studio" // networks are stored with studios
	}
	c := condition{field: field, op: r.Op}
	if r.Op == "unknown" || r.Op == "known" {
		switch field {
		case "country", "language", "genre", "contentRating", "year", "rating", "votes", "popularity", "runtime", "studio", "keyword":
			return c, nil
		default:
			return condition{}, fmt.Errorf("unsupported catalogue field %q", r.Field)
		}
	}
	switch field {
	case "title":
		keys, set, err := compileTitles(r.Op, r.Value)
		if err != nil {
			return condition{}, err
		}
		c.keys = keys
		c.keySet = set
	case "contentRating":
		levels, err := compileRatings(r.Op, r.Value)
		if err != nil {
			return condition{}, err
		}
		c.levels = levels
	case "country", "language", "genre", "studio", "keyword":
		if r.Op != "in" && r.Op != "notIn" && r.Op != "is" && r.Op != "isNot" {
			return condition{}, fmt.Errorf("unsupported %s comparison", r.Field)
		}
		vals, err := textValues(r.Value)
		if err != nil {
			return condition{}, fmt.Errorf("%s needs text values", r.Field)
		}
		if len(vals) == 0 || len(vals) > 100 {
			return condition{}, fmt.Errorf("%s needs 1–100 values", r.Field)
		}
		var out []string
		for _, v := range vals {
			v = strings.TrimSpace(v)
			if v == "" || len(v) > 120 {
				return condition{}, fmt.Errorf("invalid %s value", r.Field)
			}
			if field == "country" {
				out = append(out, CountryAliases(v)...)
			} else {
				out = append(out, strings.ToLower(v))
			}
		}
		c.values = out
	case "year", "rating", "votes", "popularity", "runtime":
		if r.Op != "is" && r.Op != "gte" && r.Op != "lte" && r.Op != "between" {
			return condition{}, fmt.Errorf("unsupported %s comparison", r.Field)
		}
		var n float64
		if json.Unmarshal(r.Value, &n) == nil {
			c.nums = []float64{n}
		} else if json.Unmarshal(r.Value, &c.nums) != nil {
			return condition{}, fmt.Errorf("%s needs numbers", r.Field)
		}
		want := 1
		if r.Op == "between" {
			want = 2
		}
		if len(c.nums) != want {
			return condition{}, fmt.Errorf("invalid %s range", r.Field)
		}
		for _, n := range c.nums {
			if n < 0 || n > 1e9 {
				return condition{}, fmt.Errorf("invalid %s value", r.Field)
			}
		}
		if want == 2 && c.nums[0] > c.nums[1] {
			return condition{}, fmt.Errorf("%s range is reversed", r.Field)
		}
	default:
		return condition{}, fmt.Errorf("unsupported catalogue field %q", r.Field)
	}
	return c, nil
}

// compileTag compiles an owner-tag condition (catalog_owner_tags) into a
// catalogue predicate, so SQL and single-title checks read the same tag
// rows. in/is match a title carrying any of the values; notIn/isNot match a
// title carrying none; known and unknown ask whether it has any tag. An
// episode or season reads its show's tags.
func compileTag(r core.CollectionRule, plugin bool) (condition, error) {
	if plugin {
		return condition{}, fmt.Errorf("tags apply only to catalogue titles")
	}
	c := condition{field: r.Field, op: "is"}
	switch r.Op {
	case "known", "unknown":
		if r.Op == "unknown" {
			c.op = "isNot"
		}
		c.predicate = &core.Filter{AnyOwnerTag: true}
		return c, nil
	case "in", "is", "notIn", "isNot":
	default:
		return condition{}, fmt.Errorf("unsupported tag comparison")
	}
	if r.Op == "notIn" || r.Op == "isNot" {
		c.op = "isNot"
	}
	vals, err := textValues(r.Value)
	if err != nil {
		return condition{}, fmt.Errorf("tag needs text values")
	}
	if len(vals) == 0 || len(vals) > 100 {
		return condition{}, fmt.Errorf("tag needs 1–100 values")
	}
	var tags []string
	for _, v := range vals {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" || strings.ContainsRune(v, 0) || len([]rune(v)) > 64 {
			return condition{}, fmt.Errorf("invalid tag value")
		}
		tags = append(tags, v)
	}
	c.predicate = &core.Filter{RequireAnyTags: tags}
	return c, nil
}

func compileTitles(op string, raw json.RawMessage) ([]core.RatingKey, map[core.RatingKey]struct{}, error) {
	switch op {
	case "in", "notIn", "is", "isNot":
	default:
		return nil, nil, fmt.Errorf("unsupported title comparison")
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil, fmt.Errorf("title needs 1–%d titles", core.MaxTitleRuleKeys)
	}
	var decVal any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&decVal); err != nil {
		return nil, nil, fmt.Errorf("title needs rating keys")
	}
	var items []any
	switch x := decVal.(type) {
	case []any:
		items = x
	case string, json.Number, map[string]any:
		items = []any{x}
	default:
		return nil, nil, fmt.Errorf("title needs rating keys")
	}
	if len(items) == 0 || len(items) > core.MaxTitleRuleKeys {
		return nil, nil, fmt.Errorf("title needs 1–%d titles", core.MaxTitleRuleKeys)
	}
	keys := make([]core.RatingKey, 0, len(items))
	set := make(map[core.RatingKey]struct{}, len(items))
	for _, item := range items {
		var keyStr string
		switch x := item.(type) {
		case string:
			keyStr = strings.TrimSpace(x)
		case json.Number:
			keyStr = strings.TrimSpace(x.String())
		case map[string]any:
			switch k := x["key"].(type) {
			case string:
				keyStr = strings.TrimSpace(k)
			case json.Number:
				keyStr = strings.TrimSpace(k.String())
			default:
				return nil, nil, fmt.Errorf("invalid title key")
			}
		default:
			return nil, nil, fmt.Errorf("invalid title key")
		}
		rk, err := core.ParseRatingKey(keyStr)
		if err != nil || !rk.IsTitleKey() {
			return nil, nil, fmt.Errorf("unknown title key %q", keyStr)
		}
		if _, dup := set[rk]; !dup {
			set[rk] = struct{}{}
			keys = append(keys, rk)
		}
	}
	return keys, set, nil
}

func textValues(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, fmt.Errorf("needs text")
	}
	var v string
	if json.Unmarshal(raw, &v) == nil {
		return []string{v}, nil
	}
	var ss []string
	if json.Unmarshal(raw, &ss) == nil {
		return ss, nil
	}
	var one struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &one) == nil && one.Name != "" {
		return []string{one.Name}, nil
	}
	var objs []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &objs) == nil {
		var out []string
		for _, o := range objs {
			if o.Name != "" {
				out = append(out, o.Name)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return nil, fmt.Errorf("needs text")
}

// compileRatings reads a content-rating rule. Values are any certification
// label or level key ("TV-PG", "PG", "gb/PG" are one level) or "NR" for
// titles without a rating; a value naming no level matches nothing. Ops are
// set membership (in, notIn, is, isNot) or a bound (gte "at least", lte "at
// most") on one rated level, which never matches unrated titles.
func compileRatings(op string, raw json.RawMessage) ([]contentrating.Level, error) {
	var values []string
	var v string
	if json.Unmarshal(raw, &v) == nil {
		values = []string{v}
	} else if json.Unmarshal(raw, &values) != nil {
		return nil, fmt.Errorf("contentRating needs text values")
	}
	if len(values) == 0 || len(values) > 100 {
		return nil, fmt.Errorf("contentRating needs 1–100 values")
	}
	var out []contentrating.Level
	seen := map[contentrating.Level]bool{}
	for _, v := range values {
		if v = strings.TrimSpace(v); v == "" || len(v) > 120 {
			return nil, fmt.Errorf("invalid contentRating value")
		}
		key, ok := contentrating.Canonical(v)
		if !ok {
			continue
		}
		l := contentrating.LevelOf(key)
		if !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	switch op {
	case "in", "notIn", "is", "isNot":
	case "gte", "lte":
		if len(values) != 1 || len(out) != 1 || out[0] == contentrating.Unrated {
			return nil, fmt.Errorf("contentRating %s needs one rating such as PG or TV-14", op)
		}
	default:
		return nil, fmt.Errorf("unsupported contentRating comparison")
	}
	return out, nil
}

// TMDB movie production countries use names; TV origins use ISO codes.
// Match both forms, never infer a country from the spoken language.
func CountryAliases(v string) []string {
	v = strings.ToLower(strings.TrimSpace(v))
	out := []string{v}
	for _, r := range language.Supported.Regions() {
		code := strings.ToLower(r.String())
		name := strings.ToLower(display.English.Regions().Name(r))
		alias := name
		if code == "us" {
			alias = "united states of america"
		}
		if code == "kr" {
			alias = "south korea"
		}
		if v == code || v == name || v == alias {
			out = append(out, code, name, alias)
			break
		}
	}
	return out
}

// ForSearch returns the filter explicit searches use: the same rules without
// the ones scoped to discovery. Only hide rules carry that scope, so a title
// visible while browsing is never hidden from search. Compile it once per
// config change; it shares the compiled conditions.
func (f *Filter) ForSearch() *Filter {
	if f == nil {
		return nil
	}
	out := &Filter{
		movieFallback:          f.movieFallback,
		showFallback:           f.showFallback,
		dialect:                f.dialect,
		probe:                  f.probe,
		rules:                  make([]rule, 0, len(f.rules)),
		pluginCatalogueSQL:     f.pluginCatalogueSQL,
		pluginCatalogueArgs:    f.pluginCatalogueArgs,
		pluginCataloguePreview: f.pluginCataloguePreview,
		pluginDiscoverySQL:     f.pluginDiscoverySQL,
	}
	for _, g := range f.rules {
		if !g.discovery {
			out.rules = append(out.rules, g)
		}
	}
	return out
}

// ForArrLibrary strips library-membership conditions from hide rules. The
// caller has already limited the rows to the Arr library's own downloads.
// Conjunctions ("all" rules, "is" groups) that depend on library membership
// are dropped so a combined hide rule never widens to its remaining clauses;
// disjunctions ("any" rules, "in" groups) drop only the membership branch and
// keep their other hide clauses. Negated groups ("isNot") containing library
// membership are dropped rather than inverted.
// If any rule was removed or rewritten, a new Filter is returned and indices
// maps each retained rule to its original position for per-rule preview counts.
func (f *Filter) ForArrLibrary() (policy *Filter, indices []int) {
	return f.forOwnedLibrary(false)
}

// ForLocalLibrary waives saved country, language and release admission
// rules for files already in the library, preserving explicit exclusions
// and rating rules.
func (f *Filter) ForLocalLibrary() (*Filter, []int) {
	return f.forOwnedLibrary(true)
}

func (f *Filter) forOwnedLibrary(local bool) (*Filter, []int) {
	if f == nil {
		return nil, nil
	}
	out := *f
	changed := false
	outRules := make([]rule, 0, len(f.rules))
	indices := make([]int, 0, len(f.rules))
	for i, r := range f.rules {
		// A positive discovery-only show rule with a hide default
		// is another way to express an allow-list.
		if local && r.action == "show" && discoveryAllowRule(r.rules) &&
			(r.typ == "show" || f.movieFallback == "hide" && onlyDiscoveryAdmission(f.rules, "movie")) &&
			(r.typ == "movie" || f.showFallback == "hide" && onlyDiscoveryAdmission(f.rules, "show")) {
			changed = true
			if r.typ != "show" {
				out.movieFallback = "show"
			}
			if r.typ != "movie" {
				out.showFallback = "show"
			}
			continue
		}
		next, keep, ruleChanged := forOwnedRule(r, local && (r.match == "any" || !hasContentRatingCondition(r.rules)))
		if ruleChanged {
			changed = true
		}
		if keep {
			outRules = append(outRules, next)
			indices = append(indices, i)
		}
	}
	if !changed {
		return f, nil
	}
	out.rules = outRules
	return &out, indices
}

func hasContentRatingCondition(conditions []condition) bool {
	return slices.ContainsFunc(conditions, func(c condition) bool {
		switch c.field {
		case "contentRating", "browse:contentRatings", "browse:excludeContentRatings", "browse:maxContentRating":
			return true
		}
		return hasContentRatingCondition(c.children)
	})
}

func onlyDiscoveryAdmission(rules []rule, typ string) bool {
	return !slices.ContainsFunc(rules, func(r rule) bool {
		return r.action == "show" && (r.typ == typ || r.typ == "mixed") && !discoveryAllowRule(r.rules)
	})
}

func discoveryAllowRule(conditions []condition) bool {
	return len(conditions) > 0 && !slices.ContainsFunc(conditions, func(c condition) bool {
		if c.field == "group" {
			return c.op == "isNot" || !discoveryAllowRule(c.children)
		}
		return !isDiscoveryAdmissionField(c) || (c.op != "is" && c.op != "in")
	})
}

func isDiscoveryAdmissionField(c condition) bool {
	switch c.field {
	case "country", "language", "browse:countries", "browse:languages", "browse:statuses", "browse:releasedFilters", "browse:releaseGate":
		return true
	}
	return false
}

func forOwnedRule(r rule, local bool) (next rule, keep, changed bool) {
	if r.action != "hide" {
		return r, true, false
	}
	conds := make([]condition, 0, len(r.rules))
	for _, c := range r.rules {
		nc, cKeep, cChanged := forOwnedCondition(c, local, r.discovery)
		if cChanged {
			changed = true
		}
		if !cKeep {
			if r.match == "all" {
				return rule{}, false, true
			}
			continue
		}
		conds = append(conds, nc)
	}
	if len(conds) == 0 {
		return rule{}, false, true
	}
	if !changed {
		return r, true, false
	}
	r.rules = conds
	return r, true, true
}

func forOwnedCondition(c condition, local, discovery bool) (next condition, keep, changed bool) {
	if ownedDiscoveryCondition(c, local, discovery) {
		return condition{}, false, true
	}
	if c.field != "group" {
		return c, true, false
	}
	// A nested conjunction or negation can qualify a rating restriction.
	if c.op != "in" && hasContentRatingCondition(c.children) {
		local = false
	}
	if c.op == "isNot" {
		if containsOwnedDiscoveryCondition(c, local, discovery) {
			return condition{}, false, true
		}
		return c, true, false
	}
	children := make([]condition, 0, len(c.children))
	for _, child := range c.children {
		nc, cKeep, cChanged := forOwnedCondition(child, local, discovery)
		if cChanged {
			changed = true
		}
		if !cKeep {
			if c.op != "in" {
				return condition{}, false, true
			}
			continue
		}
		children = append(children, nc)
	}
	if len(children) == 0 {
		if len(c.children) == 0 {
			return c, true, false
		}
		return condition{}, false, true
	}
	if !changed {
		return c, true, false
	}
	c.children = children
	return c, true, true
}

func ownedDiscoveryCondition(c condition, local, discovery bool) bool {
	if c.libraryID != 0 {
		return true
	}
	if !local || !isDiscoveryAdmissionField(c) {
		return false
	}
	switch c.field {
	case "browse:statuses", "browse:releasedFilters", "browse:releaseGate":
		return true
	}
	return discovery || c.op == "notIn" || c.op == "isNot" || c.op == "unknown" || c.op == "known"
}

func containsOwnedDiscoveryCondition(c condition, local, discovery bool) bool {
	return ownedDiscoveryCondition(c, local, discovery) || slices.ContainsFunc(c.children, func(child condition) bool {
		return containsOwnedDiscoveryCondition(child, local, discovery)
	})
}

// Facts reports the facts outside a title's row that the rules read
// (core.TitleFacts): genres, studios and networks, countries, keywords.
// Every other condition is on the row itself.
func (f *Filter) Facts() core.TitleFacts {
	if f == nil {
		return 0
	}
	var out core.TitleFacts
	var visit func(condition)
	visit = func(c condition) {
		switch c.field {
		case "genre":
			out |= core.FactGenres
		case "studio":
			out |= core.FactStudios
		case "country":
			out |= core.FactCountries
		case "keyword":
			out |= core.FactKeywords
		}
		for _, child := range c.children {
			visit(child)
		}
	}
	for _, g := range f.rules {
		for _, c := range g.rules {
			visit(c)
		}
	}
	return out
}

// Passive reports that the filter hides nothing.
func (f *Filter) Passive() bool {
	return f == nil || (!f.hasPluginCatalogueScope() && len(f.rules) == 0 && f.movieFallback != "hide" && f.showFallback != "hide")
}

// FallbackForType returns "show" or "hide" for the given media type.
func (f *Filter) FallbackForType(typ core.MediaType) string {
	if f == nil {
		return "show"
	}
	fb := f.movieFallback
	if typ == core.TypeShow || typ == core.TypeSeason || typ == core.TypeEpisode {
		fb = f.showFallback
	}
	if fb == "" {
		return "show"
	}
	return fb
}

// Fallback is "show" or "hide".
func (f *Filter) Fallback() string {
	if f == nil {
		return "show"
	}
	if f.movieFallback == "hide" || f.showFallback == "hide" {
		return "hide"
	}
	return "show"
}

// MatchedHideRule evaluates f's ordered rules against t and reports whether t
// is hidden, along with the matching hide rule's index (index >= 0) or
// byFallback == true when no rule matched and the default visibility is hide.
func (f *Filter) MatchedHideRule(ctx context.Context, t *core.Title) (hidden bool, index int, byFallback bool) {
	if f == nil || t == nil {
		return false, -1, false
	}
	if t.Type != core.TypeMovie && t.Type != core.TypeShow {
		return false, -1, false
	}
	for i, g := range f.rules {
		if g.typ != "mixed" && g.typ != string(t.Type) {
			continue
		}
		if g.hit(ctx, t) {
			if g.action == "hide" {
				return true, i, false
			}
			return false, -1, false
		}
	}
	if f.FallbackForType(t.Type) == "hide" {
		return true, -1, true
	}
	return false, -1, false
}

func (f *Filter) Hidden(ctx context.Context, t *core.Title) bool {
	hidden, _, _ := f.MatchedHideRule(ctx, t)
	return hidden
}

// Decidable reports whether every condition of every hide rule that applies
// to t's type can be judged from t's own fields. A condition on an unknown
// field (no certification, countries, genres...) answers "no match", so a
// hide rule silently lets such a title through. An unknown field in a show
// rule can only make a title hidden, never shown, so show rules don't count.
// Callers that must fail closed (a restricted viewer's rules on a summary the
// catalogue has no details for) drop titles that are not decidable.
// Known/unknown conditions and vote counts (0 is a real value) are always
// decidable.
func (f *Filter) Decidable(t *core.Title) bool {
	if f == nil || t == nil || (t.Type != core.TypeMovie && t.Type != core.TypeShow) {
		return true
	}
	for _, g := range f.rules {
		if g.action != "hide" || (g.typ != "mixed" && g.typ != string(t.Type)) {
			continue
		}
		for _, c := range g.rules {
			if c.op == "unknown" || c.op == "known" || c.field == "votes" {
				continue
			}
			if !c.known(t) {
				return false
			}
		}
	}
	return true
}

// SQLUndecidable is Decidable's complement for catalog_titles AS t: true when
// some condition of an applicable hide rule is on a field the row does not
// know. "0=1" when every row is decidable.
func (f *Filter) SQLUndecidable() string {
	if f == nil {
		return "0=1"
	}
	var parts []string
	for _, g := range f.rules {
		if g.action != "hide" {
			continue
		}
		var unknown []string
		for _, c := range g.rules {
			if c.op == "unknown" || c.op == "known" || c.field == "votes" || c.field == "title" {
				continue
			}
			if q := c.knownSQLMode(f.probe); q != "" {
				unknown = append(unknown, "NOT ("+q+")")
			}
		}
		if len(unknown) == 0 {
			continue
		}
		q := "(" + strings.Join(unknown, " OR ") + ")"
		if g.typ == "mixed" {
			q = "(t.type IN ('movie','show') AND " + q + ")"
		} else {
			q = "(t.type='" + g.typ + "' AND " + q + ")"
		}
		parts = append(parts, q)
	}
	if len(parts) == 0 {
		return "0=1"
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

func (g rule) hit(ctx context.Context, t *core.Title) bool {
	yes := g.match == "all"
	for _, c := range g.rules {
		v := c.matches(ctx, t)
		if g.match == "all" {
			yes = yes && v
		} else {
			yes = yes || v
		}
	}
	return yes
}

func (c condition) matches(ctx context.Context, t *core.Title) bool {
	if c.field == "group" {
		if len(c.children) == 0 {
			return c.op != "isNot"
		}
		yes := c.op != "in"
		for _, child := range c.children {
			hit := child.matches(ctx, t)
			if c.op == "in" {
				yes = yes || hit
			} else {
				yes = yes && hit
			}
		}
		if c.op == "isNot" {
			yes = !yes
		}
		return yes
	}
	if c.predicate != nil || c.libraryID != 0 {
		if c.predicateMatch == nil {
			return false
		}
		yes := c.predicateMatch(ctx, t)
		if c.op == "isNot" {
			yes = !yes
		}
		return yes
	}

	if c.op == "unknown" || c.op == "known" {
		return c.known(t) == (c.op == "known")
	}
	if c.field == "title" {
		if t == nil || t.Key == 0 {
			return false
		}
		_, in := c.keySet[t.Key]
		if c.op == "notIn" || c.op == "isNot" {
			return !in
		}
		return in
	}
	if c.field == "contentRating" {
		l := contentrating.LevelOf(t.ContentRating)
		switch c.op {
		case "gte":
			return l != contentrating.Unrated && l >= c.levels[0]
		case "lte":
			return l != contentrating.Unrated && l <= c.levels[0]
		}
		in := false
		for _, w := range c.levels {
			in = in || w == l
		}
		if c.op == "notIn" || c.op == "isNot" {
			return !in
		}
		return in
	}
	if len(c.nums) > 0 {
		var v float64
		switch c.field {
		case "year":
			v = float64(t.Year)
		case "rating":
			v = t.Rating
		case "votes":
			v = float64(t.VoteCount)
		case "popularity":
			v = t.Popularity
		case "runtime":
			v = t.Runtime.Minutes()
		}
		// 0 means unknown for year, rating, popularity and runtime. For votes
		// it is a real value (nobody has voted), so "votes ≤ 99" and
		// "votes is 0" match zero-vote titles (#257).
		if v == 0 && c.field != "votes" {
			return false
		}
		switch c.op {
		case "gte":
			return v >= c.nums[0]
		case "lte":
			return v <= c.nums[0]
		case "is":
			return v == c.nums[0]
		case "between":
			return v >= c.nums[0] && v <= c.nums[1]
		}
	}
	var values []string
	switch c.field {
	case "country":
		values = t.Countries
	case "genre":
		values = t.Genres
	case "studio":
		values = t.Studios
	case "keyword":
		values = t.Keywords
	case "language":
		if t.Language != "" {
			values = []string{t.Language}
		}
	}
	if len(values) == 0 {
		return false
	}
	yes := false
	for _, v := range values {
		v = strings.ToLower(v)
		matched := false
		for _, w := range c.values {
			if v == w {
				matched = true
				break
			}
		}
		if c.allCountries && !matched {
			return false
		}
		yes = yes || matched
	}
	if c.op == "notIn" || c.op == "isNot" {
		return !yes
	}
	return yes
}

func (c condition) known(t *core.Title) bool {
	if c.predicate != nil || c.libraryID != 0 {
		return t != nil && t.Key != 0
	}
	if c.field == "group" {
		for _, child := range c.children {
			if child.op != "known" && child.op != "unknown" && child.field != "votes" && !child.known(t) {
				return false
			}
		}
		return true
	}
	switch c.field {
	case "title":
		return t != nil && t.Key != 0
	case "year":
		return t.Year != 0
	case "rating":
		return t.Rating != 0
	case "votes":
		return t.VoteCount != 0
	case "popularity":
		return t.Popularity != 0
	case "runtime":
		return t.Runtime != 0
	case "language":
		return strings.TrimSpace(t.Language) != ""
	case "contentRating":
		return contentrating.LevelOf(t.ContentRating) != contentrating.Unrated
	case "country":
		return len(t.Countries) > 0
	case "genre":
		return len(t.Genres) > 0
	case "studio":
		return len(t.Studios) > 0
	case "keyword":
		return len(t.Keywords) > 0
	}
	return false
}

// runtimeRuleSeconds locates a minutes bound relative to whole seconds,
// using the same conversion as time.Duration.Minutes for exact boundaries.
func runtimeRuleSeconds(minutes float64) float64 {
	seconds := minutes * 60
	nearest := math.Round(seconds)
	n := int64(nearest)
	converted := float64(n/60) + float64(n%60)/60
	switch {
	case minutes < converted:
		return min(seconds, math.Nextafter(nearest, math.Inf(-1)))
	case minutes > converted:
		return max(seconds, math.Nextafter(nearest, math.Inf(1)))
	default:
		return nearest
	}
}

// SQLHidden returns a parameterized predicate for catalog_titles AS t.
// Hide-only rules with a show default stay an OR, which is the same predicate
// as first-match. A show rule or a hide default compiles to a CASE so the
// first match wins.
func (f *Filter) SQLHidden() (string, []any) {
	if f.Passive() {
		return "0=1", nil
	}
	if len(f.rules) == 0 {
		switch {
		case f.movieFallback == "hide" && f.showFallback == "hide":
			return "1=1", nil
		case f.movieFallback == "hide":
			return "t.type='movie'", nil
		default:
			return "t.type='show'", nil
		}
	}
	if f.legacyOr() {
		return f.sqlOr()
	}
	var b strings.Builder
	var args []any
	b.WriteString("CASE")
	for _, g := range f.rules {
		q, a := g.sqlMode(f.dialect, f.probe)
		args = append(args, a...)
		bit := "0"
		if g.action == "hide" {
			bit = "1"
		}
		b.WriteString(" WHEN ")
		b.WriteString(q)
		b.WriteString(" THEN ")
		b.WriteString(bit)
	}
	switch {
	case f.movieFallback == "hide" && f.showFallback == "hide":
		b.WriteString(" ELSE 1 END=1")
	case f.movieFallback == "hide":
		b.WriteString(" WHEN t.type='movie' THEN 1 ELSE 0 END=1")
	case f.showFallback == "hide":
		b.WriteString(" WHEN t.type='show' THEN 1 ELSE 0 END=1")
	default:
		b.WriteString(" ELSE 0 END=1")
	}
	return b.String(), args
}

// SQLHiddenForType specializes the policy for a known media type. This
// retains first-match ordering while dropping rules for other media types.
func (f *Filter) SQLHiddenForType(typ core.MediaType) (string, []any) {
	if f == nil {
		return "0=1", nil
	}
	return f.specializeForType(typ).SQLHidden()
}

// SQLShownForType specializes the policy for a known media type while keeping
// a single allow rule sargable (no wrapping CASE).
func (f *Filter) SQLShownForType(typ core.MediaType) (string, []any) {
	if f == nil {
		return "1=1", nil
	}
	return f.specializeForType(typ).SQLShown()
}

func (f *Filter) specializeForType(typ core.MediaType) *Filter {
	fb := f.FallbackForType(typ)
	cp := &Filter{movieFallback: fb, showFallback: fb, dialect: f.dialect, probe: f.probe}
	for _, r := range f.rules {
		if r.typ == "mixed" || r.typ == string(typ) {
			r.typ = "mixed"
			cp.rules = append(cp.rules, r)
		}
	}
	return cp
}

func (f *Filter) legacyOr() bool {
	if f.movieFallback == "hide" || f.showFallback == "hide" {
		return false
	}
	for _, g := range f.rules {
		if g.action == "show" {
			return false
		}
	}
	return true
}

func (f *Filter) sqlOr() (string, []any) {
	var groups []string
	var args []any
	for _, g := range f.rules {
		q, a := g.sqlMode(f.dialect, f.probe)
		args = append(args, a...)
		groups = append(groups, "("+q+")")
	}
	return strings.Join(groups, " OR "), args
}

func (g rule) sql(d store.Dialect) (string, []any) {
	return g.sqlMode(d, false)
}

func (g rule) sqlMode(d store.Dialect, probe bool) (string, []any) {
	var rules []string
	var args []any
	for _, c := range g.rules {
		q, a := c.sqlMode(d, probe)
		args = append(args, a...)
		rules = append(rules, "("+q+")")
	}
	join := " AND "
	if g.match == "any" {
		join = " OR "
	}
	q := "1=1"
	if len(rules) > 0 {
		q = "(" + strings.Join(rules, join) + ")"
	}
	if g.typ != "mixed" {
		q = "t.type=? AND " + q
		args = append([]any{g.typ}, args...)
	}
	return q, args
}

func (c condition) sql(d store.Dialect) (string, []any) {
	return c.sqlMode(d, false)
}

func (c condition) sqlMode(d store.Dialect, probe bool) (string, []any) {
	if c.field == "group" {
		parts := []string{}
		args := []any{}
		for _, child := range c.children {
			q, a := child.sqlMode(d, probe)
			parts = append(parts, "("+q+")")
			args = append(args, a...)
		}
		if len(parts) == 0 {
			if c.op == "isNot" {
				return "0=1", nil
			}
			return "1=1", nil
		}
		join := " AND "
		if c.op == "in" {
			join = " OR "
		}
		q := "(" + strings.Join(parts, join) + ")"
		if c.op == "isNot" {
			q = "NOT " + q
		}
		return q, args
	}

	if c.predicate != nil || c.libraryID != 0 {
		if c.predicateSQL == "" {
			return "0=1", nil
		}
		predicate, args := c.predicateSQL, c.predicateArgs
		if d == store.Postgres {
			if facet, ok := c.pluginTextFacet(); ok {
				var where strings.Builder
				where.WriteString(pluginTextFacetExists)
				args = []any{facet.Field}
				AppendPluginTextMatch(&where, &args, facet.Values, true)
				where.WriteByte(')')
				predicate = where.String()
			}
		}
		q := "(" + predicate + ")"
		if c.op == "isNot" {
			q = "NOT " + q
		}
		return q, args
	}

	if c.op == "unknown" || c.op == "known" {
		q := c.knownSQLMode(probe)
		if c.op == "unknown" {
			q = "NOT (" + q + ")"
		}
		return q, nil
	}
	if c.field == "title" {
		if len(c.keys) == 0 {
			if c.op == "notIn" || c.op == "isNot" {
				return "1=1", nil
			}
			return "0=1", nil
		}
		args := make([]any, len(c.keys))
		for i, k := range c.keys {
			args[i] = int64(k)
		}
		op := " IN ("
		if c.op == "notIn" || c.op == "isNot" {
			op = " NOT IN ("
		}
		return "t.key" + op + store.Placeholders(len(c.keys)) + ")", args
	}
	if c.field == "contentRating" {
		var q string
		switch c.op {
		case "gte":
			q = "t.content_rating_rank>0 AND t.content_rating_rank>=?"
		case "lte":
			q = "t.content_rating_rank>0 AND t.content_rating_rank<=?"
		default:
			q = "0=1"
			if len(c.levels) > 0 {
				q = "t.content_rating_rank IN (" + store.Placeholders(len(c.levels)) + ")"
			}
			if c.op == "notIn" || c.op == "isNot" {
				q = "NOT (" + q + ")"
			}
		}
		args := make([]any, len(c.levels))
		for i, l := range c.levels {
			args[i] = int(l)
		}
		return q, args
	}
	if len(c.nums) > 0 {
		col := map[string]string{"year": "year", "rating": "rating", "votes": "vote_count", "popularity": "popularity", "runtime": "runtime_sec"}[c.field]
		col = "t." + col
		op := map[string]string{"gte": ">=", "lte": "<=", "is": "=", "between": ">="}[c.op]
		q := col + op + "?"
		if c.field != "votes" { // 0 is unknown except for votes (see matches)
			q = col + ">0 AND " + q
		}
		lower := c.nums[0]
		if c.field == "runtime" {
			lower = runtimeRuleSeconds(lower)
		}
		integer := c.field == "year" || c.field == "runtime" || c.field == "votes"
		var bound any = lower
		if integer {
			// pgx encodes a parameter inferred as an integer by truncating it.
			// Apply the comparison's rounding explicitly on both backends.
			switch c.op {
			case "gte", "between":
				bound = int64(math.Ceil(lower))
			case "lte":
				bound = int64(math.Floor(lower))
			case "is":
				if math.Trunc(lower) != lower {
					return "0=1", nil
				}
				bound = int64(lower)
			}
		}
		args := []any{bound}
		if c.op == "between" {
			q += " AND " + col + "<=?"
			upper := c.nums[1]
			if c.field == "runtime" {
				upper = runtimeRuleSeconds(upper)
			}
			if integer {
				args = append(args, int64(math.Floor(upper)))
			} else {
				args = append(args, upper)
			}
		}
		return q, args
	}
	switch c.field {
	case "country", "genre", "studio", "keyword":
		limit := ""
		if probe {
			limit = " LIMIT 1 OFFSET 0"
		}
		if c.allCountries {
			pred, args := store.FoldShadowInSQL(d, "co.country", "co.country_fold", c.values)
			return "EXISTS (SELECT 1 FROM catalog_countries co WHERE co.key=t.key" + limit + ") AND NOT EXISTS (SELECT 1 FROM catalog_countries co WHERE co.key=t.key AND NOT (" + pred + ")" + limit + ")", args
		}
		table, col := "catalog_countries", "country"
		switch c.field {
		case "genre":
			table, col = "catalog_genres", "genre"
		case "studio":
			table, col = "catalog_studios", "studio"
		case "keyword":
			table, col = "catalog_keywords", "keyword"
		}
		pred, args := store.FoldShadowInSQL(d, "lf."+col, "lf."+col+"_fold", c.values)
		match := "EXISTS (SELECT 1 FROM " + table + " lf WHERE lf.key=t.key AND " + pred + limit + ")"
		if c.op == "notIn" || c.op == "isNot" {
			// Known values only: a title with none of this facet is not hidden.
			return "EXISTS (SELECT 1 FROM " + table + " lf WHERE lf.key=t.key" + limit + ") AND NOT (" + match + ")", args
		}
		return match, args
	default:
		q, args := store.FoldInSQL(d, "t.language", c.values)
		if c.op == "notIn" || c.op == "isNot" {
			q = "NOT (" + q + ")"
		}
		return "t.language<>'' AND " + q, args
	}
}

func (c condition) knownSQLMode(probe bool) string {
	if c.predicate != nil || c.libraryID != 0 {
		return "1=1"
	}
	if c.field == "group" {
		parts := []string{"1=1"}
		for _, child := range c.children {
			if child.op == "known" || child.op == "unknown" || child.field == "votes" || child.field == "title" {
				continue
			}
			parts = append(parts, "("+child.knownSQLMode(probe)+")")
		}
		return strings.Join(parts, " AND ")
	}
	limit := ""
	if probe {
		limit = " LIMIT 1 OFFSET 0"
	}
	switch c.field {
	case "title":
		return "1=1"
	case "year":
		return "t.year>0"
	case "rating":
		return "t.rating>0"
	case "votes":
		return "t.vote_count>0"
	case "popularity":
		return "t.popularity>0"
	case "runtime":
		return "t.runtime_sec>0"
	case "language":
		return "t.language<>''"
	case "contentRating":
		return "t.content_rating_rank>0"
	case "country":
		return "EXISTS (SELECT 1 FROM catalog_countries lf WHERE lf.key=t.key" + limit + ")"
	case "genre":
		return "EXISTS (SELECT 1 FROM catalog_genres lf WHERE lf.key=t.key" + limit + ")"
	case "studio":
		return "EXISTS (SELECT 1 FROM catalog_studios lf WHERE lf.key=t.key" + limit + ")"
	case "keyword":
		return "EXISTS (SELECT 1 FROM catalog_keywords lf WHERE lf.key=t.key" + limit + ")"
	}
	return "0=1"
}

// CatchCountsSQL returns one movie count and one show count per rule, in
// order. A title is counted on the first rule it matches.
func (f *Filter) CatchCountsSQL() (string, []any) {
	if f == nil || len(f.rules) == 0 {
		return "", nil
	}
	var cols []string
	var args []any
	for i := range f.rules {
		for _, typ := range []string{"movie", "show"} {
			var b strings.Builder
			b.WriteString("(")
			for j := 0; j < i; j++ {
				if j > 0 {
					b.WriteString(" AND ")
				}
				pq, pa := f.rules[j].sql(f.dialect)
				b.WriteString("NOT (")
				b.WriteString(pq)
				b.WriteString(")")
				args = append(args, pa...)
			}
			if i > 0 {
				b.WriteString(" AND ")
			}
			q, a := f.rules[i].sql(f.dialect)
			b.WriteString(q)
			b.WriteString(" AND t.type=?)")
			args = append(args, a...)
			args = append(args, typ)
			cols = append(cols, "COALESCE(SUM(CASE WHEN "+b.String()+" THEN 1 ELSE 0 END),0)")
		}
	}
	return strings.Join(cols, ","), args
}

// BindCatalogue compiles compound conditions using the catalogue's indexed
// browse compiler. It returns a copy; shared policies remain immutable.
func (f *Filter) BindCatalogue(compile func(core.Filter) (string, []any, error), evaluate func(context.Context, string, []any, *core.Title) bool, bindLibrary func(core.LibraryID, string) (string, []any, func(context.Context, *core.Title) bool)) (*Filter, error) {
	if f == nil {
		return f, nil
	}
	out := *f
	out.rules = append([]rule(nil), f.rules...)
	var bind func(condition) (condition, error)
	bind = func(c condition) (condition, error) {
		if c.libraryID != 0 && bindLibrary != nil {
			c.predicateSQL, c.predicateArgs, c.predicateMatch = bindLibrary(c.libraryID, c.op)
			// The binder handles both operators so a removed library
			// never matches, even for a negative comparison.
			c.op = "is"
		}
		if c.predicate != nil {
			q, a, err := compile(*c.predicate)
			if err != nil {
				return c, err
			}
			c.predicateSQL = q
			c.predicateArgs = a
			c.predicateMatch = func(ctx context.Context, t *core.Title) bool { return evaluate(ctx, q, a, t) }
		}
		c.children = append([]condition(nil), c.children...)
		for i, child := range c.children {
			v, err := bind(child)
			if err != nil {
				return c, err
			}
			c.children[i] = v
		}
		return c, nil
	}
	for i, g := range out.rules {
		g.rules = append([]condition(nil), g.rules...)
		for j, c := range g.rules {
			v, err := bind(c)
			if err != nil {
				return nil, err
			}
			g.rules[j] = v
		}
		out.rules[i] = g
	}
	return &out, nil
}

// SQLShown exposes the indexed predicates of an allow-only policy. Every
// match has the same action, so rule order does not affect visibility.
func (f *Filter) SQLShown() (string, []any) {
	if f != nil && f.movieFallback == "hide" && f.showFallback == "hide" && len(f.rules) > 0 {
		allowOnly := true
		for _, r := range f.rules {
			if r.action != "show" {
				allowOnly = false
				break
			}
		}
		if allowOnly {
			return f.sqlOr()
		}
	}
	q, a := f.SQLHidden()
	return "NOT (" + q + ")", a
}

// SQLHiddenKeys returns an index-driven key subquery that is a superset of
// every title of typ that f can hide, when f's fallback is "show" and every
// applicable hide rule has a selective indexed driver (title key, keyword or
// country). When ok is true and query is empty, f hides no titles of typ.
// Callers still AND the result with SQLHidden() for exact first-match semantics.
func (f *Filter) SQLHiddenKeys(typ core.MediaType) (string, []any, bool) {
	if f == nil || f.Passive() {
		return "", nil, true
	}
	if typ != "" {
		if f.FallbackForType(typ) == "hide" {
			return "", nil, false
		}
	} else if f.movieFallback == "hide" || f.showFallback == "hide" {
		return "", nil, false
	}
	var parts []string
	var args []any
	for _, g := range f.rules {
		if g.action != "hide" {
			continue
		}
		if typ != "" && g.typ != "mixed" && g.typ != string(typ) {
			continue
		}
		q, a, ok := g.hiddenKeysSQL(f.dialect)
		if !ok {
			return "", nil, false
		}
		if q == "" {
			continue
		}
		parts = append(parts, q)
		args = append(args, a...)
	}
	if len(parts) == 0 {
		return "", nil, true
	}
	return strings.Join(parts, " UNION "), args, true
}

func (g rule) hiddenKeysSQL(d store.Dialect) (string, []any, bool) {
	if len(g.rules) == 0 {
		return "", nil, false
	}
	if g.match == "any" {
		var parts []string
		var args []any
		for _, c := range g.rules {
			q, a, ok := c.indexedKeysSQL(d)
			if !ok {
				return "", nil, false
			}
			if q != "" {
				parts = append(parts, q)
				args = append(args, a...)
			}
		}
		return strings.Join(parts, " UNION "), args, true
	}
	for _, c := range g.rules {
		if q, a, ok := c.indexedKeysSQL(d); ok {
			return q, a, true
		}
	}
	return "", nil, false
}

func (c condition) indexedKeysSQL(d store.Dialect) (string, []any, bool) {
	if c.field == core.RuleFieldTag && c.op == "is" && c.predicate != nil && len(c.predicate.RequireAnyTags) > 0 {
		tags := c.predicate.RequireAnyTags
		args := make([]any, 0, 2*len(tags))
		for range 2 {
			for _, tag := range tags {
				args = append(args, tag)
			}
		}
		match := "ot.tag IN (" + store.Placeholders(len(tags)) + ")"
		return "SELECT ot.key FROM catalog_owner_tags ot WHERE " + match +
			" UNION SELECT child.key FROM catalog_owner_tags ot JOIN catalog_titles child ON child.show_key=ot.key WHERE " + match, args, true
	}
	if c.predicate != nil || c.op == "unknown" || c.op == "known" {
		return "", nil, false
	}
	switch c.field {
	case "group":
		if c.op == "isNot" || len(c.children) == 0 {
			return "", nil, false
		}
		if c.op == "in" {
			var parts []string
			var args []any
			for _, child := range c.children {
				q, a, ok := child.indexedKeysSQL(d)
				if !ok {
					return "", nil, false
				}
				if q != "" {
					parts = append(parts, q)
					args = append(args, a...)
				}
			}
			return strings.Join(parts, " UNION "), args, true
		}
		for _, child := range c.children {
			if q, a, ok := child.indexedKeysSQL(d); ok {
				return q, a, true
			}
		}
		return "", nil, false
	case "title":
		if c.op != "in" && c.op != "is" {
			return "", nil, false
		}
		if len(c.keys) == 0 {
			return "", nil, true
		}
		args := make([]any, len(c.keys))
		for i, k := range c.keys {
			args[i] = int64(k)
		}
		return "SELECT key FROM catalog_titles WHERE key IN (" + store.Placeholders(len(c.keys)) + ")", args, true
	case "keyword":
		if (c.op != "in" && c.op != "is") || len(c.values) == 0 {
			return "", nil, false
		}
		pred, args := store.FoldShadowInSQL(d, "keyword", "keyword_fold", c.values)
		return "SELECT key FROM catalog_keywords WHERE " + pred, args, true
	case "country":
		if (c.op != "in" && c.op != "is") || len(c.values) == 0 {
			return "", nil, false
		}
		pred, args := store.FoldShadowInSQL(d, "country", "country_fold", c.values)
		return "SELECT key FROM catalog_countries WHERE " + pred, args, true
	default:
		return "", nil, false
	}
}

func viewerGroupHasCondition(g *core.FilterGroup) bool {
	if g == nil {
		return false
	}
	return g.Watched != nil || g.Unwatched != nil || g.InProgress != nil || g.History != nil ||
		g.Favorite != nil || g.RatingAtLeast != nil || g.Watchlist != nil || g.OnWatchlist != nil ||
		g.LastViewedAfter > 0 || g.LastViewedBefore > 0 || g.StateField != ""
}

func validViewerStateOperator(op string) bool {
	switch op {
	case "=", "==", "!=", "!==", "<<", "<", "<<=", "<=", ">>", ">", ">>=", ">=":
		return true
	default:
		return false
	}
}

// HasViewerState reports whether any compiled rule in f contains a viewer-state
// condition.
func (f *Filter) HasViewerState() bool {
	if f == nil {
		return false
	}
	var walk func(condition) bool
	walk = func(c condition) bool {
		if c.field == "viewer" {
			return true
		}
		for _, child := range c.children {
			if walk(child) {
				return true
			}
		}
		return false
	}
	for _, g := range f.rules {
		for _, c := range g.rules {
			if walk(c) {
				return true
			}
		}
	}
	return false
}

// RulesHaveViewerState reports whether specs contain any viewer-state condition
// (including nested inside rule groups).
func RulesHaveViewerState(specs []core.LibraryExclusion) bool {
	var walk func([]core.CollectionRule, int) bool
	walk = func(rules []core.CollectionRule, depth int) bool {
		if depth > 8 {
			return false
		}
		for _, r := range rules {
			if r.Field == "viewer" {
				return true
			}
			if r.Field == "group" {
				var children []core.CollectionRule
				if json.Unmarshal(r.Value, &children) == nil && walk(children, depth+1) {
					return true
				}
			}
		}
		return false
	}
	for _, s := range specs {
		if walk(s.Rules, 0) {
			return true
		}
	}
	return false
}
