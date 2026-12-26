package libraryfilter

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// PluginTitlePolicy carries the viewer predicates for projected plugin
// Movie/Series titles. The plugin library's own policy is applied separately.
type PluginTitlePolicy struct {
	Rules                    *Filter
	Movie, Show              core.Filter
	BlockedGenres            []string
	HiddenKeys               []core.RatingKey
	RecordingViewer          int64
	RatingCap                string
	UseOwnerTags             bool
	UseOwnerCollectionLabels bool
	AllowOwnerIncludes       bool
	DigitalOnly              bool
	ReleaseCutoff            int64
	AllowUpcoming            bool
	Now                      int64
}

// PluginTitleProjection contains trusted SQL expressions for the fields that
// Project exposes to the catalogue viewer rules. Lists select one text column
// called value. An absent field has the same zero value as a projected Title.
type PluginTitleProjection struct {
	Key     string
	Viewer  int64
	Numbers map[string]string
	Lists   map[string]string
}

// ProjectedPluginShownSQL compiles the direct-access rule set, preserving
// first-match order. Unknown plugin facts are evaluated as such, including
// explicit Known/Unknown conditions and negative matches on empty lists.
func (f *Filter) ProjectedPluginShownSQL(typ core.MediaType, fields PluginTitleProjection, d store.Dialect) (string, []any) {
	if f.Passive() || (typ != core.TypeMovie && typ != core.TypeShow) {
		return "1=1", nil
	}
	var sql strings.Builder
	var args []any
	for _, g := range f.rules {
		if g.typ != "mixed" && g.typ != string(typ) {
			continue
		}
		join := " AND "
		if g.match == "any" {
			join = " OR "
		}
		match, bind := projectedConditions(g.rules, join, typ, fields, d)
		if sql.Len() == 0 {
			sql.WriteString("CASE ")
		}
		sql.WriteString("WHEN " + match + " THEN " + ruleBit(g.action == "show") + " ")
		args = append(args, bind...)
	}
	fallback := ruleBit(f.FallbackForType(typ) != "hide")
	if sql.Len() == 0 {
		return fallback + "=1", nil
	}
	return sql.String() + "ELSE " + fallback + " END=1", args
}

func ruleBit(ok bool) string {
	if ok {
		return "1"
	}
	return "0"
}

func projectedConditions(conds []condition, join string, typ core.MediaType, fields PluginTitleProjection, d store.Dialect) (string, []any) {
	if len(conds) == 0 {
		return ruleBit(join == " AND ") + "=1", nil
	}
	parts := make([]string, 0, len(conds))
	var args []any
	for _, c := range conds {
		match, bind := c.projectedSQL(typ, fields, d)
		parts = append(parts, "("+match+")")
		args = append(args, bind...)
	}
	return "(" + strings.Join(parts, join) + ")", args
}

func (c condition) projectedSQL(typ core.MediaType, p PluginTitleProjection, d store.Dialect) (string, []any) {
	if c.field == "group" {
		join := " AND "
		if c.op == "in" {
			join = " OR "
		}
		match, args := projectedConditions(c.children, join, typ, p, d)
		if c.op == "isNot" {
			match = "NOT (" + match + ")"
		}
		return match, args
	}
	if c.field == "viewer" && c.predicate != nil && c.predicate.Group != nil {
		match, args := compilePluginViewerGroup(c.predicate.Group, p.Viewer)
		if c.op == "isNot" {
			match = "NOT (" + match + ")"
		}
		return match, args
	}
	if c.predicate != nil || c.libraryID != 0 {
		if c.predicateSQL == "" {
			return "0=1", nil
		}
		from := "catalog_titles t WHERE t.key=" + p.Key + " AND "
		if c.libraryID != 0 {
			// Membership rules depend on the key and projected type only.
			from = "(SELECT " + p.Key + " AS key, '" + string(typ) + "' AS type) t WHERE "
		}
		match := "EXISTS (SELECT 1 FROM " + from + "(" + c.predicateSQL + "))"
		if c.op == "isNot" {
			match = "NOT " + match
		}
		return match, c.predicateArgs
	}
	if c.field == "title" {
		match, args := c.sql(d)
		return strings.ReplaceAll(match, "t.key", p.Key), args
	}
	if list := p.Lists[c.field]; list != "" {
		from := " FROM (" + list + ") facet"
		known := "EXISTS (SELECT 1" + from + ")"
		switch c.op {
		case "known":
			return known, nil
		case "unknown":
			return "NOT " + known, nil
		}
		in, args := store.FoldInSQL(d, "facet.value", c.values)
		match := "EXISTS (SELECT 1" + from + " WHERE " + in + ")"
		if c.op == "notIn" || c.op == "isNot" {
			return known + " AND NOT " + match, args
		}
		return match, args
	}
	if number := p.Numbers[c.field]; number != "" {
		if c.op == "known" || c.op == "unknown" {
			op := "<>"
			if c.op == "unknown" {
				op = "="
			}
			return number + op + "0", nil
		}

		match, args := c.sql(d)
		col := map[string]string{"contentRating": "content_rating_rank", "year": "year", "rating": "rating", "votes": "vote_count", "popularity": "popularity", "runtime": "runtime_sec"}[c.field]
		return strings.ReplaceAll(match, "t."+col, number), args
	}
	return ruleBit(c.matches(context.Background(), &core.Title{Type: typ})) + "=1", nil
}

// PluginShelfStatic is a candidate superset for the full viewer policy.
// Viewer history, favourites and ratings stay live: their positive matches
// are bounded by the viewer's state, and a playback heartbeat never rewrites
// catalogue admission. An allow rule driven by viewer state may admit a
// title a later static rule would hide, so keep that admission conservative.
func (f *Filter) PluginShelfStatic() *Filter {
	if f == nil {
		return nil
	}
	var dynamic func([]condition) bool
	dynamic = func(conditions []condition) bool {
		for _, c := range conditions {
			if c.field == "viewer" || dynamic(c.children) {
				return true
			}
		}
		return false
	}
	out := *f
	// Unlisting is checked on each candidate read, including retained refs.
	// Including it here would change the published program when the sparse
	// detection index becomes ready or the first item is unlisted.
	out.pluginDiscoverySQL = ""
	out.rules = make([]rule, 0, len(f.rules))
	for _, rule := range f.rules {
		if dynamic(rule.rules) {
			if rule.action == "show" {
				return nil
			}
			continue
		}
		out.rules = append(out.rules, rule)
	}
	return &out
}
