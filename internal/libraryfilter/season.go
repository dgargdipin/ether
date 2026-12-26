package libraryfilter

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Season rules (core.RuleMediaSeason groups) judge a show's seasons, not
// titles. They are compiled apart from the title rules and evaluated against
// season coordinates in memory and in the stored child index.

type seasonCondition struct {
	field, op string
	nums      []int
	texts     []string
}

type seasonRule struct {
	action, match string
	conds         []seasonCondition
}

func compileSeasonGroup(i int, s core.LibraryExclusion, action string, plugin bool) (seasonRule, error) {
	if plugin {
		return seasonRule{}, fmt.Errorf("group %d: season rules apply to TV show libraries only", i+1)
	}
	switch s.Scope {
	case "", core.VisibilityEverywhere:
	default:
		return seasonRule{}, fmt.Errorf("group %d: season rules apply everywhere", i+1)
	}
	if s.Match != "all" && s.Match != "any" {
		return seasonRule{}, fmt.Errorf("group %d: match must be all or any", i+1)
	}
	if len(s.Rules) == 0 || len(s.Rules) > 64 {
		return seasonRule{}, fmt.Errorf("group %d needs 1–64 conditions", i+1)
	}
	g := seasonRule{action: action, match: s.Match}
	for _, r := range s.Rules {
		c, err := compileSeasonCondition(r)
		if err != nil {
			return seasonRule{}, fmt.Errorf("group %d: %w", i+1, err)
		}
		g.conds = append(g.conds, c)
	}
	return g, nil
}

func compileSeasonCondition(r core.CollectionRule) (seasonCondition, error) {
	c := seasonCondition{field: r.Field, op: r.Op}
	switch r.Field {
	case core.RuleFieldSeasonNumber:
		switch r.Op {
		case "is", "isNot", "gte", "lte":
			var n float64
			if err := json.Unmarshal(r.Value, &n); err != nil || n < 0 || n != float64(int(n)) {
				return c, fmt.Errorf("season number must be a whole number of 0 or more")
			}
			c.nums = []int{int(n)}
		case "in", "notIn":
			var ns []float64
			if err := json.Unmarshal(r.Value, &ns); err != nil || len(ns) == 0 {
				return c, fmt.Errorf("choose at least one season number")
			}
			for _, n := range ns {
				if n < 0 || n != float64(int(n)) {
					return c, fmt.Errorf("season number must be a whole number of 0 or more")
				}
				c.nums = append(c.nums, int(n))
			}
		default:
			return c, fmt.Errorf("invalid season number comparison")
		}
	case core.RuleFieldSeasonTitle:
		switch r.Op {
		case "is", "isNot", "contains":
			var s string
			if err := json.Unmarshal(r.Value, &s); err != nil || strings.TrimSpace(s) == "" {
				return c, fmt.Errorf("enter a season name")
			}
			c.texts = []string{strings.ToLower(strings.TrimSpace(s))}
		case "in", "notIn":
			var ss []string
			if err := json.Unmarshal(r.Value, &ss); err != nil {
				return c, fmt.Errorf("enter a season name")
			}
			for _, s := range ss {
				if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
					c.texts = append(c.texts, s)
				}
			}
			if len(c.texts) == 0 {
				return c, fmt.Errorf("enter a season name")
			}
		default:
			return c, fmt.Errorf("invalid season name comparison")
		}
	default:
		return c, fmt.Errorf("season rules can only use the season number or season name")
	}
	return c, nil
}

func (c seasonCondition) matches(number int, title string) bool {
	switch c.field {
	case core.RuleFieldSeasonNumber:
		switch c.op {
		case "is":
			return number == c.nums[0]
		case "isNot":
			return number != c.nums[0]
		case "gte":
			return number >= c.nums[0]
		case "lte":
			return number <= c.nums[0]
		case "in":
			return slices.Contains(c.nums, number)
		case "notIn":
			return !slices.Contains(c.nums, number)
		}
	case core.RuleFieldSeasonTitle:
		t := strings.ToLower(strings.TrimSpace(title))
		switch c.op {
		case "is":
			return t == c.texts[0]
		case "isNot":
			return t != c.texts[0]
		case "contains":
			return strings.Contains(t, c.texts[0])
		case "in":
			return slices.Contains(c.texts, t)
		case "notIn":
			return !slices.Contains(c.texts, t)
		}
	}
	return false
}

func (g seasonRule) hit(number int, title string) bool {
	all := g.match == "all"
	for _, c := range g.conds {
		v := c.matches(number, title)
		if all && !v {
			return false
		}
		if !all && v {
			return true
		}
	}
	return all
}

// HasSeasonRules reports whether f carries any season rule.
func (f *Filter) HasSeasonRules() bool {
	return f != nil && len(f.seasonRules) > 0
}

// SeasonHidden reports whether a matching rule hides this season.
func (f *Filter) SeasonHidden(number int, title string) bool {
	hidden, _ := f.SeasonDecision(number, title)
	return hidden
}

// SeasonDecision distinguishes an explicit Show rule from no match.
func (f *Filter) SeasonDecision(number int, title string) (hidden, matched bool) {
	if f != nil {
		for _, g := range f.seasonRules {
			if g.hit(number, title) {
				return g.action == "hide", true
			}
		}
	}
	return false, false
}

// SeasonRuleSpecs returns the season groups of rules, in order.
func SeasonRuleSpecs(rules []core.LibraryExclusion) []core.LibraryExclusion {
	var out []core.LibraryExclusion
	for _, r := range rules {
		if core.IsSeasonRule(r) {
			out = append(out, r)
		}
	}
	return out
}

// SeasonDecisionSQL compiles the same first-match decision as SeasonDecision.
// number and title are SQL expressions for the season number and folded title.
// The caller supplies numeric decisions so it can combine several libraries.
func (f *Filter) SeasonDecisionSQL(d store.Dialect, number, title, hidden, shown, fallback string) (string, []any) {
	if !f.HasSeasonRules() {
		return fallback, nil
	}
	var sql strings.Builder
	var args []any
	sql.WriteString("CASE")
	for _, rule := range f.seasonRules {
		predicates := make([]string, 0, len(rule.conds))
		for _, cond := range rule.conds {
			column := number
			if cond.field == core.RuleFieldSeasonTitle {
				column = title
			}
			predicate, values := cond.sql(d, column)
			predicates = append(predicates, predicate)
			args = append(args, values...)
		}
		join := " AND "
		if rule.match == "any" {
			join = " OR "
		}
		decision := shown
		if rule.action == "hide" {
			decision = hidden
		}
		sql.WriteString(" WHEN " + strings.Join(predicates, join) + " THEN " + decision)
	}
	sql.WriteString(" ELSE " + fallback + " END")
	return sql.String(), args
}

func (c seasonCondition) sql(d store.Dialect, column string) (string, []any) {
	args := make([]any, 0, len(c.nums)+len(c.texts))
	for _, n := range c.nums {
		args = append(args, n)
	}
	for _, text := range c.texts {
		args = append(args, text)
	}
	switch c.op {
	case "is":
		return column + "=?", args
	case "isNot":
		return column + "<>?", args
	case "gte":
		return column + ">=?", args
	case "lte":
		return column + "<=?", args
	case "contains":
		return store.Contains(d, column, "?"), args
	case "notIn":
		return column + " NOT IN (" + store.Placeholders(len(args)) + ")", args
	default: // in
		return column + " IN (" + store.Placeholders(len(args)) + ")", args
	}
}
