package catalog

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// One sort-name order serves every protocol's alphabet jump: Plex's
// firstCharacter buckets and Jellyfin and Emby's NameStartsWith,
// NameStartsWithOrGreater and NameLessThan. Each is a half-open range of
// the stored sort title (SortTitle: lower case, leading English article
// dropped, Latin accents folded), compared byte-wise (catalog_titles'
// sort_title is COLLATE "C" on PostgreSQL), so every bound is a seek on
// the sort_title indexes and never a scan.

// sortNameRange is the range [lo, hi) of sort titles a filter's name bounds
// admit; hi "" is unbounded above.
type sortNameRange struct {
	lo, hi  string
	bounded bool // some bound is set
	none    bool // the bounds admit no title
}

func sortNameRangeOf(f core.Filter) sortNameRange {
	lo, hi, bounded, none := core.SortNameBounds(f)
	return sortNameRange{lo: lo, hi: hi, bounded: bounded, none: none}
}

// sql is r's predicate on col (a sort_title column).
func (r sortNameRange) sql(col string) (string, []any) {
	switch {
	case r.none:
		return "0=1", nil
	case r.hi == "" && r.lo == "":
		return "", nil
	case r.hi == "":
		return col + " >= ?", []any{r.lo}
	case r.lo == "":
		return col + " < ?", []any{r.hi}
	}
	return col + " >= ? AND " + col + " < ?", []any{r.lo, r.hi}
}

// childSortNameCond is r's predicate on a season or episode table, whose
// sort_title keeps the database's default collation on PostgreSQL. An
// empty sort title (a row with no name) never matches a bound.
func (c *Catalog) childSortNameCond(alias string, r sortNameRange) (string, []any) {
	col := alias + ".sort_title"
	if store.DialectOf(c.db) == store.Postgres {
		col += ` COLLATE "C"`
	}
	cond, args := r.sql(col)
	if cond == "" || r.none {
		return cond, args
	}
	return alias + ".sort_title<>'' AND " + cond, args
}

// jumpBuckets are the jump-bar buckets (catalog_facet_tally's 'first'
// values, jumpBucketSQL) that together are exactly r, when r starts and
// ends on bucket edges: "" (the start of '#'), a letter, or '{' (the start
// of '~'). A total over them is then a sum of tally rows.
func jumpBuckets(r sortNameRange) ([]any, bool) {
	edge := func(s string, end bool) (int, bool) {
		switch {
		case s == "" && end:
			return 28, true
		case s == "":
			return 0, true
		case s == "{":
			return 27, true
		case len(s) == 1 && s[0] >= 'a' && s[0] <= 'z':
			return int(s[0]-'a') + 1, true
		}
		return 0, false
	}
	lo, okLo := edge(r.lo, false)
	hi, okHi := edge(r.hi, true)
	if !r.bounded || r.none || !okLo || !okHi || lo >= hi {
		return nil, false
	}
	out := make([]any, 0, hi-lo)
	for i := lo; i < hi; i++ {
		switch i {
		case 0:
			out = append(out, "#")
		case 27:
			out = append(out, "~")
		default:
			out = append(out, string(rune('A'+i-1)))
		}
	}
	return out, true
}
