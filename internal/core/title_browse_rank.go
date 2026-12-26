package core

// TitleBrowseRank is a trusted, parameterized SELECT over one stored title
// scope. Its columns are rating_key, sort_value and sort_title. The catalogue
// combines these narrow rows before fetching the page's title payloads.
type TitleBrowseRank struct {
	SQL  string
	Args []any
	// Membership omits all sort expressions, so counts can share a cache
	// across sorts. CacheArgs expresses moving clock bounds as offsets.
	MembershipSQL  string
	MembershipArgs []any
	CacheArgs      []any
	// LookupSQL is the same scope, restricted by its indexed key. The
	// outer query supplies candidate.rating_key.
	LookupSQL     string
	LookupRankSQL string
	// WholeItemScope identifies equal source predicates on whole items.
	// A collection with a matching source scope only contributes parts.
	WholeItemScope string
	PartsSQL       string
	PartsCountSQL  string
	CountSQL       string
	CountArgs      []any
	// BoundarySQL returns the next Unix second that can change the scope
	// without a write (or NULL when no scheduled transition remains).
	BoundarySQL  string
	BoundaryArgs []any
	CollectionID int64
	// PluginLibrary is the library that owns the keys, including keys
	// surfaced in a collection. Distinct owners have disjoint keys.
	PluginLibrary LibraryID
}

// TitleIndexOrderSQL packs the parent, disc, index and title tuple into one
// value so native roots and plugin rows can share the same ordered union.
func TitleIndexOrderSQL(postgres bool, parentTitle, parentKey, disc, index, title string) string {
	fixed := func(value string) string {
		if postgres {
			return "lpad(CAST((" + value + ") AS TEXT),20,'0')"
		}
		return "printf('%020d',(" + value + "))"
	}
	separator := "char(1)"
	if postgres {
		separator = "chr(1)"
	}
	return "(" + parentTitle + " || " + separator + " || " + fixed(parentKey) + " || " + fixed(disc) + " || " + fixed(index) + " || " + title + ")"
}

// SplitPluginTitleFilter separates MediaBrowser's title predicates from
// kind-specific facets and selectors. Both plugin libraries and picked
// collection entries apply these to the same projected title fields.
func SplitPluginTitleFilter(f Filter) (*Filter, Filter) {
	projection := &Filter{
		Genres: f.Genres, Studio: f.Studio, Studios: f.Studios, Tags: f.Tags, TagNames: f.TagNames,
		FirstCharacter: f.FirstCharacter, NameStartsWith: f.NameStartsWith,
		NameStartsWithOrGreater: f.NameStartsWithOrGreater, NameLessThan: f.NameLessThan,
		YearFrom: f.YearFrom, YearTo: f.YearTo, Years: f.Years,
		ContentRatings: f.ContentRatings, ReleasedFilters: f.ReleasedFilters,
		MinRating: f.MinRating, MinRuntime: f.MinRuntime, MaxRuntime: f.MaxRuntime,
	}
	_, _, nameBound, _ := SortNameBounds(*projection)
	if !nameBound && len(f.Genres)+len(f.Studios)+len(f.Tags)+len(f.TagNames)+len(f.Years)+len(f.ContentRatings)+len(f.ReleasedFilters) == 0 &&
		f.Studio == "" && f.YearFrom == 0 && f.YearTo == 0 && f.MinRating == 0 && f.MinRuntime == 0 && f.MaxRuntime == 0 {
		return nil, f
	}
	f.Genres, f.Studio, f.Studios, f.Tags, f.TagNames = nil, "", nil, nil, nil
	f.FirstCharacter, f.NameStartsWith, f.NameStartsWithOrGreater, f.NameLessThan = "", "", "", ""
	f.YearFrom, f.YearTo, f.Years = 0, 0, nil
	f.ContentRatings, f.ReleasedFilters = nil, nil
	f.MinRating, f.MinRuntime, f.MaxRuntime = 0, 0, 0
	return projection, f
}
