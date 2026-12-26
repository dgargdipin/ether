package libraryfilter

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// NetworkFacetSeek identifies an indexed superset of a rule's matches.
// The caller must still apply the complete first-match policy.
type NetworkFacetSeek struct {
	Where      string
	Args       []any
	Genre      bool
	GenreWhere string
	GenreArgs  []any
	Year       bool
	Keywords   []string
	Score      string
	ScoreArgs  []any
	FactField  string
	FactWhere  string
	FactArgs   []any
	FactText   bool
	TitleKeys  []core.RatingKey
}

// NetworkFacetSeeks covers every way a show can be allowed by a
// default-hide policy. A nil result means at least one allow path has no
// supported index condition. An empty result means the policy shows no shows.
func (f *Filter) NetworkFacetSeeks() []NetworkFacetSeek {
	if f == nil || f.FallbackForType(core.TypeShow) != "hide" {
		return nil
	}
	seeks := make([]NetworkFacetSeek, 0, len(f.rules))
	for _, rule := range f.rules {
		if rule.action != "show" || (rule.typ != "show" && rule.typ != "mixed") {
			continue
		}
		branches := networkFacetBranches(rule.rules, rule.match == "any", f.dialect)
		if len(branches) == 0 || len(seeks)+len(branches) > 64 {
			return nil
		}
		seeks = append(seeks, branches...)
	}
	return seeks
}

// A conjunction may use any covered condition as a candidate selector. A
// disjunction needs a selector for each alternative to preserve every match.
func networkFacetBranches(conditions []condition, anyOf bool, dialect store.Dialect) []NetworkFacetSeek {
	var out []NetworkFacetSeek
	for _, c := range conditions {
		var branches []NetworkFacetSeek
		if c.field == "group" && c.op != "isNot" {
			branches = networkFacetBranches(c.children, c.op == "in", dialect)
		} else if seek, ok := c.networkFacet(dialect); ok {
			branches = []NetworkFacetSeek{seek}
		}
		if anyOf {
			if len(branches) == 0 || len(out)+len(branches) > 64 {
				return nil
			}
			out = append(out, branches...)
			continue
		}
		if len(branches) == 0 {
			continue
		}
		if len(out) == 0 {
			out = branches
			continue
		}
		if len(out)*len(branches) > 64 {
			continue
		}
		var next []NetworkFacetSeek
		for _, left := range out {
			for _, right := range branches {
				next = append(next, left.And(right))
			}
		}
		out = next
	}
	return out
}

// And retains usable selectors from two required branches. A title may match
// two genre conditions through different rows, so only one genre selector is
// safe on the same candidate row.
func (a NetworkFacetSeek) And(b NetworkFacetSeek) NetworkFacetSeek {
	if !a.Genre && b.Genre {
		a.GenreWhere, a.GenreArgs = b.GenreWhere, b.GenreArgs
	}
	if !a.Genre || !b.Genre {
		a.Where = "(" + a.Where + ") AND (" + b.Where + ")"
		a.Args = append(slices.Clone(a.Args), b.Args...)
		a.Genre, a.Year = a.Genre || b.Genre, a.Year || b.Year
	}
	if len(a.Keywords) == 0 {
		a.Keywords = b.Keywords
	}
	if a.Score == "" {
		a.Score, a.ScoreArgs = b.Score, b.ScoreArgs
	}
	if a.FactField == "" {
		a.FactField, a.FactWhere, a.FactArgs, a.FactText = b.FactField, b.FactWhere, b.FactArgs, b.FactText
	}
	if len(a.TitleKeys) == 0 {
		a.TitleKeys = b.TitleKeys
	}
	return a
}

func (c condition) networkFacet(dialect store.Dialect) (NetworkFacetSeek, bool) {
	switch c.field {
	case "title":
		if (c.op == "is" || c.op == "in") && len(c.keys) > 0 {
			return NetworkFacetSeek{Where: "1=1", TitleKeys: c.keys}, true
		}
	case "genre":
		switch c.op {
		case "known":
			return NetworkFacetSeek{Where: "f.genre<>''", Genre: true, GenreWhere: "f.genre<>''"}, true
		case "is", "in":
			args := make([]any, len(c.values))
			for i, name := range c.values {
				args[i] = name
			}
			column := "f.genre"
			if dialect == store.SQLite && slices.ContainsFunc(c.values, func(value string) bool { return !store.IsASCII(value) }) {
				column = "unicode_lower(f.genre)"
			}
			where := column + " IN (" + store.Placeholders(len(args)) + ")"
			return NetworkFacetSeek{Where: where, Args: args, Genre: true, GenreWhere: where, GenreArgs: args}, true
		}
	case "keyword":
		if c.op == "is" || c.op == "in" {
			return NetworkFacetSeek{Where: "1=1", Keywords: c.values}, true
		}
	case "rating":
		switch c.op {
		case "is", "gte", "lte", "between", "known", "unknown":
			where, args := c.sql(dialect)
			switch c.op {
			case "unknown":
				where = "t.rating<=0"
			case "between":
				// Keep a single lower bound so SQLite seeks to the actual
				// range, instead of starting at the generic known-score floor.
				if c.nums[0] > 0 {
					where = "t.rating BETWEEN ? AND ?"
				} else {
					where, args = "t.rating>0 AND t.rating<=?", args[1:]
				}
			case "gte":
				if c.nums[0] > 0 {
					where = "t.rating>=?"
				} else {
					where, args = "t.rating>0", nil
				}
			}
			return NetworkFacetSeek{Where: "1=1", Score: strings.ReplaceAll(where, "t.rating", "r.rating"), ScoreArgs: args}, true
		}
	case "votes", "popularity", "runtime":
		col := map[string]string{"votes": "t.vote_count", "popularity": "t.popularity", "runtime": "t.runtime_sec"}[c.field]
		where, args := c.sql(dialect)
		if c.op == "unknown" {
			where = col + "<=0"
		}
		return NetworkFacetSeek{Where: "1=1", FactField: c.field, FactWhere: strings.ReplaceAll(where, col, "m.number"), FactArgs: args}, true
	case "language", "country", "studio":
		switch c.op {
		case "known":
			where := "1=1"
			if c.field == "language" {
				where = "m.text_value<>''"
			}
			return NetworkFacetSeek{Where: "1=1", FactField: c.field, FactWhere: where, FactText: true}, true
		case "unknown":
			if c.field == "language" {
				return NetworkFacetSeek{Where: "1=1", FactField: c.field, FactWhere: "m.text_value=''", FactText: true}, true
			}
		case "is", "in":
			column := "m.text_value"
			if dialect == store.SQLite && slices.ContainsFunc(c.values, func(value string) bool { return !store.IsASCII(value) }) {
				column = "unicode_lower(m.text_value)"
			}
			args := make([]any, len(c.values))
			for i, value := range c.values {
				args[i] = value
			}
			return NetworkFacetSeek{Where: "1=1", FactField: c.field,
				FactWhere: column + " IN (" + store.Placeholders(len(args)) + ")", FactArgs: args, FactText: true}, true
		}
	case "year", "contentRating":
		where, args := c.sql(dialect)
		where = strings.ReplaceAll(where, "t.content_rating_rank", "f.rating_rank")
		where = strings.ReplaceAll(where, "t.year", "f.year")
		return NetworkFacetSeek{Where: where, Args: args, Year: c.field == "year"}, true
	}
	return NetworkFacetSeek{}, false
}
