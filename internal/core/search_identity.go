package core

import (
	"context"
	"fmt"
	"strings"
)

// CanonicalSearchPage is a page of already-authorized search results after
// resolving duplicate catalogue identities.
type CanonicalSearchPage struct {
	Items            []Title
	Total            int
	ExactTitlePrefix int
	Named            bool
}

// TitleSearchKey carries a stored root's relevance without loading the
// catalogue row. Non-title search sources use the same scores at merge time.
type TitleSearchKey struct {
	Key      RatingKey
	Score    float64
	NameRank TitleNameRank
}

// SearchPageOrder identifies an explicit order applied within each name
// match tier. The default keeps relevance ordering.
type SearchPageOrder struct {
	Sort                 SortOrder
	Desc                 bool
	SeriesTitleSort      bool
	EpisodeTitleTieBreak bool
	CollectionTitleOrder bool
	EpisodeOrder         *IndexedSeasonFilter
	MatchEpisodeParents  bool
	StartAt, AdjacentTo  RatingKey
}

// Indexed reports whether both stored search ranks and live search results
// expose the sort's fields without loading a stored candidate.
func (o SearchPageOrder) Indexed() bool {
	switch o.Sort {
	case "", SortKey, SortTitle, SortYear, SortRating, SortPopularity, SortDuration, SortReleased, SortAdded, SortRandom, SortContentRating, SortIndex, SortEpisodeSequence, SortLastViewed:
		return true
	default:
		return false
	}
}

// StoredPluginSearchRank is a trusted SQL source built by the plugin store.
// Each row has key, name_rank, score and popularity columns. The source has
// already applied the viewer and library's eligibility predicates.
type StoredPluginSearchRank struct {
	SQL               string
	Args              []any
	TitleOrder        bool
	SortFacts         bool
	CollectionLibrary LibraryID
}

// SearchProviderLimit bounds each provider contribution independently of
// client pagination, so count-only requests share the same provider result.
const SearchProviderLimit = 100

// SearchLeadingResults supplies an independently ranked result after the
// keyword read has established query-wide title confidence and membership.
type SearchLeadingResults func(ctx context.Context, named bool, total int) ([]Title, error)

// SearchPluginIndexOrder matches the durable sort tuple for plugin items.
func SearchPluginIndexOrder(t Title) string {
	return fmt.Sprintf("%s\x01%020d%020d%020d%s", strings.ToLower(t.ParentTitle), t.ParentKey, max(t.Disc, 1),
		t.ItemIndex, EffectiveSortTitle(t.Title, t.SortTitle))
}
