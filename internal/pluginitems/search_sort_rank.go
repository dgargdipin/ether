package pluginitems

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// OrderStoredSearchRanks adds only the sort facts needed by the outer page.
// The key join happens after the text, credit, and visibility predicates.
func (s *Service) OrderStoredSearchRanks(ctx context.Context, rank core.StoredPluginSearchRank, policy TitleRankPolicy, order core.SearchPageOrder, library core.Library) core.StoredPluginSearchRank {
	if rank.SQL == "" || order.Sort == "" || order.Sort == core.SortRandom || order.Sort == core.SortKey ||
		order.Sort == core.SortUpdated {
		return rank
	}
	pg := store.DialectOf(s.db) == store.Postgres
	from := " JOIN plugin_items i ON " + pluginRatingKeySQL("i.seq") + "=matched.key"
	var fromArgs, sortArgs []any
	title := "i.sort_title"
	index := "i.browse_item_index"
	partKey := "0"
	if library.CollectionID > 0 {
		if pg {
			from = " JOIN plugin_collection_items r ON r.rating_key=matched.key AND r.collection_id=? AND r.library_id=?" +
				" CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=r.source_ref LIMIT 1) i"
		} else {
			from = " JOIN plugin_collection_items r ON r.rating_key=matched.key AND r.collection_id=? AND r.library_id=?" +
				" JOIN plugin_items i ON i.item_ref=r.source_ref"
		}
		fromArgs = []any{library.CollectionID, int64(library.ID)}
		title = "r.sort_title"
		index = "CASE WHEN r.part_key>0 THEN r.idx ELSE i.browse_item_index END"
		partKey = "r.part_key"
	}
	number, second, label, tie := "0.0", "0", "''", "''"
	switch order.Sort {
	case core.SortTitle:
		label = title
		if rank.TitleOrder {
			tie = "matched.member_ref"
		}
		if order.SeriesTitleSort {
			root := "(WITH RECURSIVE ancestry(item_ref,parent_ref,sort_title,depth) AS (" +
				"SELECT p.item_ref,p.parent_ref,p.sort_title,1 FROM plugin_items p WHERE p.item_ref=i.parent_ref UNION ALL " +
				"SELECT p.item_ref,p.parent_ref,p.sort_title,a.depth+1 FROM ancestry a JOIN plugin_items p ON p.item_ref=a.parent_ref " +
				"WHERE a.depth<4) SELECT sort_title FROM ancestry ORDER BY depth DESC LIMIT 1)"
			if levels := policy.LevelTypes[core.TypeEpisode]; len(levels) > 0 {
				label = "CASE WHEN i.level IN (" + store.Placeholders(len(levels)) + ") THEN COALESCE(NULLIF(" + root + ",'')," + title + ") ELSE " + title + " END"
				for _, level := range levels {
					sortArgs = append(sortArgs, level)
				}
			}
		}
		if order.EpisodeTitleTieBreak {
			tie = title
		}
	case core.SortAdded:
		number = "i.added_at"
	case core.SortReleased:
		number = "i.released"
	case core.SortYear:
		number = projectedTitleYear(store.DialectOf(s.db))
	case core.SortRating:
		number = "i.rating"
	case core.SortPopularity:
		number = "matched.popularity"
	case core.SortDuration:
		duration := "COALESCE(" + positiveRankField(pg, policy.DurationFields(), true) + ",0)"
		if library.CollectionID > 0 {
			duration = "CASE WHEN r.part_key>0 THEN COALESCE((SELECT part.duration_sec FROM plugin_item_parts part WHERE " +
				pluginRatingKeySQL("part.seq") + "=r.part_key),0) ELSE " + duration + " END"
		}
		number = duration
	case core.SortContentRating:
		number = "i.browse_display_level"
	case core.SortPlayed, core.SortLastViewed:
		number = "COALESCE((SELECT w.last_viewed_at FROM state_watch w WHERE w.user_id=? AND w.rating_key=matched.key AND w.last_viewed_at>0),0)"
		sortArgs = append(sortArgs, core.CatalogViewerID(ctx))
	case core.SortIndex:
		parentTitle := "COALESCE((SELECT lower(p.title) FROM plugin_items p WHERE p.item_ref=i.parent_ref),'')"
		parentKey := "COALESCE((SELECT " + pluginRatingKeySQL("p.seq") + " FROM plugin_items p WHERE p.item_ref=i.parent_ref),0)"
		if library.CollectionID > 0 {
			parentTitle = "CASE WHEN " + partKey + ">0 THEN lower(i.title) ELSE " + parentTitle + " END"
			parentKey = "CASE WHEN " + partKey + ">0 THEN " + pluginRatingKeySQL("i.seq") + " ELSE " + parentKey + " END"
		}
		label = core.TitleIndexOrderSQL(pg, parentTitle, parentKey, "i.browse_disc", index, title)
	case core.SortEpisodeSequence:
		number, sortArgs = policy.searchSeasonPosition()
		second = "i.idx"
	}
	rank.SQL = "SELECT matched.*," + number + " AS search_sort_number," + second + " AS search_sort_secondary," +
		label + " AS search_sort_title," + tie + " AS search_sort_title_secondary FROM (" + rank.SQL + ") matched" + from
	rank.Args = append(append(sortArgs, rank.Args...), fromArgs...)
	rank.SortFacts = true
	return rank
}

func (p TitleRankPolicy) searchSeasonPosition() (string, []any) {
	var season string
	var args []any
	if episodes := p.LevelTypes[core.TypeEpisode]; len(episodes) > 0 {
		season = "WHEN i.level IN (" + store.Placeholders(len(episodes)) + ") THEN "
		for _, level := range episodes {
			args = append(args, level)
		}
		position, bind := p.pluginSeasonPosition(core.TypeEpisode)
		season += position
		args = append(args, bind...)
	}
	if len(p.SeasonLevels) > 0 {
		season += " WHEN i.level IN (" + store.Placeholders(len(p.SeasonLevels)) + ") THEN i.idx"
		for _, level := range p.SeasonLevels {
			args = append(args, level)
		}
	}
	if strings.TrimSpace(season) == "" {
		return "0", nil
	}
	return "CASE " + season + " ELSE 0 END", args
}
