package libraryfilter

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ProjectedPluginShown compiles rules whose facts have the same meaning on
// a flat plugin title and its stored row. Other rules keep the title evaluator.
func (f *Filter) ProjectedPluginShown(typ core.MediaType, genreKeys []string, d store.Dialect) (string, []any, bool) {
	if f == nil || (typ != core.TypeMovie && typ != core.TypeShow) {
		return "1=1", nil, true
	}
	var cases []string
	var args []any
	for _, rule := range f.specializeForType(typ).rules {
		var conditions []string
		for _, c := range rule.rules {
			query, bind, ok := projectedPluginCondition(c, genreKeys, d)
			if !ok {
				return "", nil, false
			}
			conditions = append(conditions, "("+query+")")
			args = append(args, bind...)
		}
		join, match := " AND ", "1=1"
		if rule.match == "any" {
			join, match = " OR ", "0=1"
		}
		if len(conditions) > 0 {
			match = strings.Join(conditions, join)
		}
		result := "1"
		if rule.action == "hide" {
			result = "0"
		}
		cases = append(cases, " WHEN ("+match+") THEN "+result)
	}
	fallback := "1"
	if f.FallbackForType(typ) == "hide" {
		fallback = "0"
	}
	if len(cases) == 0 {
		return fallback + "=1", nil, true
	}
	return "(CASE" + strings.Join(cases, "") + " ELSE " + fallback + " END)=1", args, true
}

func projectedPluginCondition(c condition, genreKeys []string, d store.Dialect) (string, []any, bool) {
	switch c.field {
	case "group":
		var terms []string
		var args []any
		for _, child := range c.children {
			where, bind, ok := projectedPluginCondition(child, genreKeys, d)
			if !ok {
				return "", nil, false
			}
			terms = append(terms, "("+where+")")
			args = append(args, bind...)
		}
		if len(terms) == 0 {
			if c.op == "isNot" {
				return "0=1", nil, true
			}
			return "1=1", nil, true
		}
		join := " AND "
		if c.op == "in" {
			join = " OR "
		}
		where := "(" + strings.Join(terms, join) + ")"
		if c.op == "isNot" {
			where = "NOT " + where
		}
		return where, args, true
	case "country", "keyword", "language", "votes":
		// The flat title projector supplies none of these facts.
		if c.matches(context.Background(), &core.Title{}) {
			return "1=1", nil, true
		}
		return "0=1", nil, true
	case "title":
		query, args := c.sql(d)
		key := fmt.Sprintf("(%d+i.seq)", core.PluginKeyOffset)
		return strings.ReplaceAll(query, "t.key", key), args, true
	case "rating":
		query, args := c.sql(d)
		query = strings.ReplaceAll(query, "t.rating>0", "t.rating<>0")
		return strings.ReplaceAll(query, "t.rating", "i.rating"), args, true
	case "genre":
		// A declared but unindexed genre fact or a fallback genre projection
		// cannot be answered by the field table.
		if genreKeys == nil {
			return "", nil, false
		}
		if len(genreKeys) == 0 {
			if c.op == "unknown" {
				return "1=1", nil, true
			}
			return "0=1", nil, true
		}
		keys := make([]string, 0, len(genreKeys))
		for _, k := range genreKeys {
			keys = append(keys, "'"+strings.ReplaceAll(k, "'", "''")+"'")
		}
		// Match strings.TrimSpace in the title projector on either engine.
		trim := "trim"
		if d == store.Postgres {
			trim = "btrim"
		}
		const space = "\t\n\v\f\r \u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"
		text := trim + "(lf.v_text,'" + space + "')"
		prefix := "EXISTS (SELECT 1 FROM plugin_item_fields lf WHERE lf.item_ref=i.item_ref AND lf.field IN (" + strings.Join(keys, ",") + ") AND " + text + "<>''"
		const suffix = " LIMIT 1 OFFSET 0)"
		known := prefix + suffix
		switch c.op {
		case "known":
			return known, nil, true
		case "unknown":
			return "NOT " + known, nil, true
		}
		lower := "unicode_lower"
		if d == store.Postgres {
			lower = "ether_search_lower"
		}
		args := make([]any, len(c.values))
		for n, value := range c.values {
			args[n] = value
		}
		match := prefix + " AND " + lower + "(" + text + ") IN (" + store.Placeholders(len(args)) + ")" + suffix
		if c.op == "notIn" || c.op == "isNot" {
			match = known + " AND NOT " + match
		}
		return match, args, true
	default:
		return "", nil, false
	}
}
