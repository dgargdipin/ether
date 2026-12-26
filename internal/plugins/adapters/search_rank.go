package adapters

import (
	"context"
	"reflect"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

// StoredPluginSearchRanks supplies a stored FTS rank source plus the bounded
// live matches of a kind whose search does not expand people or containers.
func (c *KindCatalog) StoredPluginSearchRanks(ctx context.Context, lib core.Library, query string, q frontend.ItemQuery,
	viewer libraryfilter.PluginTitlePolicy) (core.StoredPluginSearchRank, []core.Title, bool, error) {
	if !storedPluginSearchFilter(q.Filter) || !c.items.TitleProjectionReady(ctx) {
		// An upgrade still projecting stored items searches them live.
		return core.StoredPluginSearchRank{}, nil, false, nil
	}
	if len(q.Filter.Credits) > 0 {
		// Match the title filter: credit groups supersede a bare Person.
		q.Filter.Person = 0
	}
	if q.Filter.Person != 0 && !core.IsPluginPersonID(q.Filter.Person) {
		return core.StoredPluginSearchRank{}, nil, true, nil
	}
	if lib.Source == core.LibraryCollection {
		return c.storedCollectionSearchRanks(ctx, lib, query, q, viewer)
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return core.StoredPluginSearchRank{}, nil, false, err
	}
	levels, matched := searchLevelsForQuery(rec.Decl, lib.Present, q)
	if !matched {
		return core.StoredPluginSearchRank{}, nil, true, nil
	}
	var expand []string
	for _, level := range rec.Decl.Levels {
		if len(levels) != 0 && !slices.Contains(levels, level.Key) {
			continue
		}
		if rec.Decl.Browse.LiveSearch && rec.Decl.Browse.Expand.ExpandsLevel(level.Key) {
			expand = append(expand, level.Key)
		}
	}

	ctx = core.WithExplicitSearch(ctx)
	policy, err := c.items.DiscoveryPolicy(ctx, lib)
	if err != nil {
		return core.StoredPluginSearchRank{}, nil, false, err
	}
	plan := pluginitems.SearchQuery{
		NoTotal: true, Query: strings.TrimSpace(query), Policy: policy, LibraryID: rec.LibraryID,
		ViewerID: core.CatalogViewerID(ctx), Levels: levels, Watched: q.Watched,
		PersonID: q.Filter.Person, ExcludeKeys: q.Filter.ExcludeKeys,
		Facets: mapFilterToFacets(rec.Decl, q.Filter), Limit: min(core.SearchProviderLimit, pluginitems.MaxBrowseLimit),
	}
	global := q.SearchView == ""
	if len(q.Filter.TabRules) > 0 || q.Filter.TabFallback != "" {
		tab, err := c.items.CompilePolicy(ctx, rec.LibraryID, q.Filter.TabRules, q.Filter.TabFallback)
		if err != nil {
			return core.StoredPluginSearchRank{}, nil, true, err
		}
		plan.TabPolicy = tab.ForSearch()
	}
	rankPolicy := pluginSearchTitleRankPolicy(ctx, rec, lib, q, viewer)
	rank, ok, err := c.items.StoredSearchRanks(ctx, plan, rankPolicy, q.Resumable, global)
	if err != nil || !ok {
		return rank, nil, ok, err
	}
	var people core.StoredPluginSearchRank
	if len(q.Filter.Facets) == 0 && len(q.Filter.TabRules) == 0 && q.Filter.TabFallback == "" {
		people, err = c.items.StoredPeopleSearchRanks(ctx, plan, rankPolicy, q.Resumable, global,
			experience.PluginPeopleTitleSearchScore, experience.PersonMatchScore)
		if err != nil {
			return core.StoredPluginSearchRank{}, nil, true, err
		}
	}
	activeLive := rec.Decl.Browse.LiveSearch && c.mgr != nil && c.IsPluginLibraryActive(ctx, lib)
	var children core.StoredPluginSearchRank
	if activeLive {
		children, err = c.items.StoredContainerSearchRanks(ctx, plan, rankPolicy, rank, expand, q.Resumable)
		if err != nil {
			return core.StoredPluginSearchRank{}, nil, true, err
		}
	}
	rank = pluginitems.MergeStoredPluginSearchRanks(rank, people, children)
	rank = c.items.OrderStoredSearchRanks(ctx, rank, rankPolicy, pluginSearchSort(q), lib)
	if !activeLive {
		return rank, nil, true, nil
	}

	c.collectPluginSearchOffer(ctx, rec, lib, q, plan)
	live := c.mergeLiveSearch(ctx, rec, plan, nil)
	projected, err := c.projectSearchHits(ctx, rec, lib, plan, q, live, 0, nil)
	if err == nil && q.SearchView != "" && q.Sort.IsLastViewed() {
		err = c.items.LoadTitleHistory(ctx, core.CatalogViewerID(ctx), projected)
	}
	if global {
		for i := range projected {
			projected[i].SearchScore = min(projected[i].SearchScore, 1) * 0.82
		}
	}
	return rank, projected, true, err
}

func (c *KindCatalog) storedCollectionSearchRanks(ctx context.Context, lib core.Library, query string, q frontend.ItemQuery, viewer libraryfilter.PluginTitlePolicy) (core.StoredPluginSearchRank, []core.Title, bool, error) {
	ctx = core.WithExplicitSearch(ctx)
	rec, browse, matched, err := c.browseQuery(ctx, lib, q, "", 1)
	if err != nil || !matched {
		return core.StoredPluginSearchRank{}, nil, true, err
	}
	if q.Role != "" || q.Level != "" {
		levels, ok := searchLevelsForQuery(rec.Decl, lib.Present, q)
		if !ok {
			return core.StoredPluginSearchRank{}, nil, true, nil
		}
		if len(levels) > 0 {
			for i := len(levels) - 1; i >= 0; i-- {
				if (browse.Level != "" && levels[i] != browse.Level) || (len(browse.Levels) > 0 && !slices.Contains(browse.Levels, levels[i])) {
					levels = slices.Delete(levels, i, i+1)
				}
			}
			if len(levels) == 0 {
				return core.StoredPluginSearchRank{}, nil, true, nil
			}
			browse.Levels, browse.Level = levels, ""
		}
	}
	browse.Policy, browse.ScopePolicy, browse.TabPolicy = browse.Policy.ForSearch(), browse.ScopePolicy.ForSearch(), browse.TabPolicy.ForSearch()
	rankPolicy := pluginSearchTitleRankPolicy(ctx, rec, lib, q, viewer)
	rank, err := c.items.StoredCollectionSearchRanks(ctx, query, browse, rankPolicy, q.Resumable)
	projection := lib
	projection.ID = rec.LibraryID
	rank = c.items.OrderStoredSearchRanks(ctx, rank, rankPolicy, pluginSearchSort(q), projection)
	rank.CollectionLibrary = lib.ID
	return rank, nil, true, err
}

func (c *KindCatalog) StoredSearchCollectionTitles(ctx context.Context, lib core.Library, q frontend.ItemQuery, keys []core.RatingKey) (map[core.RatingKey]experience.PluginItemView, error) {
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return nil, err
	}
	items, err := c.items.StoredSearchCollectionItems(ctx, lib.CollectionID, rec.LibraryID, keys)
	if err != nil {
		return nil, err
	}
	projection := lib
	projection.ID = rec.LibraryID
	titles, err := c.projectIndexedPage(ctx, rec, projection, q, items)
	if err != nil {
		return nil, err
	}
	out := make(map[core.RatingKey]experience.PluginItemView, len(titles))
	for _, title := range titles {
		out[title.Key] = experience.PluginItemView{Library: projection, Title: title}
	}
	return out, nil
}

func pluginSearchTitleRankPolicy(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, q frontend.ItemQuery, viewer libraryfilter.PluginTitlePolicy) pluginitems.TitleRankPolicy {
	q.Filter.SaferPlexRating = q.Filter.SaferPlexRating || core.PlexSaferRating(ctx)
	policy := pluginTitleRankPolicy(rec, lib, q, viewer, core.CatalogViewerID(ctx))
	policy.SearchSeason, policy.SearchRegular = q.Season, q.RegularEpisodesOnly
	policy.SearchFilter, _ = core.SplitPluginTitleFilter(q.Filter)
	policy.SearchCredits = q.Filter.Credits
	policy.SearchCollection = lib.CollectionID
	if q.Filter.Type != "" {
		for typ := range policy.LevelTypes {
			if typ != q.Filter.Type {
				delete(policy.LevelTypes, typ)
			}
		}
	}
	flat := flatAudioQuery(rec.Decl, lib.Present, q)
	policy.SearchFlatAudio = flat
	for _, level := range rec.Decl.Levels {
		title := pluginitems.Project(core.KindItem{Key: core.PluginKey(1), Level: level.Key}, rec.Decl, lib.Present)
		if title.Type == core.TypeSeason {
			policy.SeasonLevels = append(policy.SeasonLevels, level.Key)
		}
		if title.Type == core.TypeEpisode && rec.Decl.LevelDepth(level.Key) == 1 {
			policy.FirstChildLevels = append(policy.FirstChildLevels, level.Key)
		}
		if title.MediaClass == core.MediaClassMusic && title.MediaRole == core.MediaRoleTrack {
			policy.MusicTrackLevels = append(policy.MusicTrackLevels, level.Key)
		}
		if flat {
			incarnation := flatAlbumIncarnation(title)
			if q.MatchesItemTypes(incarnation) && q.AllowsPluginTypeName(string(incarnation.Type), incarnation.MediaClass) {
				policy.LevelTypes[title.Type] = append(policy.LevelTypes[title.Type], level.Key)
				policy.MusicLevels[incarnation.MediaRole] = append(policy.MusicLevels[incarnation.MediaRole], level.Key)
			}
		}
	}
	return policy
}

func (c *KindCatalog) StoredSearchTitles(ctx context.Context, q frontend.ItemQuery, keys []core.RatingKey) (map[core.RatingKey]experience.PluginItemView, error) {
	views, err := c.ItemsMany(ctx, keys)
	if err != nil || !wantsMBType(q, "Audio") {
		return views, err
	}
	flatByLibrary := make(map[core.LibraryID]bool)
	for key, view := range views {
		flat, known := flatByLibrary[view.Library.ID]
		if !known {
			rec, err := c.kindForLibrary(ctx, view.Library)
			if err != nil {
				return nil, err
			}
			flat = flatAudioQuery(rec.Decl, view.Library.Present, q)
			flatByLibrary[view.Library.ID] = flat
		}
		if flat && view.Playable && view.Unavailable == nil {
			view.Title = flatAlbumIncarnation(view.Title)
			views[key] = view
		}
	}
	return views, nil
}

func storedPluginSearchFilter(f core.Filter) bool {
	_, rest := core.SplitPluginTitleFilter(f)
	rest.Type, rest.Person, rest.Query, rest.Group = "", 0, "", nil
	rest.ExcludeKeys, rest.Facets, rest.Credits, rest.TabRules, rest.TabFallback = nil, nil, nil, nil, ""
	rest.SaferPlexRating = false
	return reflect.DeepEqual(rest, core.Filter{})
}

func pluginSearchSort(q frontend.ItemQuery) core.SearchPageOrder {
	return core.SearchPageOrder{
		Sort: q.Sort, Desc: q.Desc, SeriesTitleSort: q.SeriesTitleSort, EpisodeTitleTieBreak: q.EpisodeTitleTieBreak,
	}
}
