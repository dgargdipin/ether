package adapters

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// TitleProjectionReady says every stored item carries its browse projection.
func (c *KindCatalog) TitleProjectionReady(ctx context.Context) bool {
	return c.items.TitleProjectionReady(ctx)
}

// RootTitleBrowseRank shares the plugin browse policy and type-to-level
// mapping. Its rows carry only the key and values needed by the union sort.
func (c *KindCatalog) RootTitleBrowseRank(ctx context.Context, lib core.Library, q frontend.ItemQuery, policy libraryfilter.PluginTitlePolicy) (core.TitleBrowseRank, error) {
	if q.PluginTitleFilter == nil {
		q.PluginTitleFilter, q.Filter = core.SplitPluginTitleFilter(q.Filter)
	}
	rec, bq, matched, err := c.browseQuery(ctx, lib, q, "", q.Limit)
	if err != nil || !matched {
		return core.TitleBrowseRank{}, err
	}
	q.Filter.SaferPlexRating = q.Filter.SaferPlexRating || core.PlexSaferRating(ctx)
	rank := pluginTitleRankPolicy(rec, lib, q, policy, core.CatalogViewerID(ctx))
	return c.items.TitleBrowseRank(ctx, bq, q.Sort, rank.DurationFields(), q.Resumable, rank)
}

func pluginTitleRankPolicy(rec pluginitems.KindRecord, lib core.Library, q frontend.ItemQuery, policy libraryfilter.PluginTitlePolicy, viewerID int64) pluginitems.TitleRankPolicy {
	levelTypes := make(map[core.MediaType][]string)
	musicLevels := make(map[core.MediaRole][]string)
	levels := rec.Decl.Levels
	if len(levels) == 0 {
		levels = []plugins.KindLevel{{}}
	}
	for _, level := range levels {
		t := pluginitems.Project(core.KindItem{Key: core.PluginKey(1), Level: level.Key}, rec.Decl, lib.Present)
		if q.MatchesItemTypes(t) && q.AllowsPluginTypeName(string(t.Type), t.MediaClass) {
			levelTypes[t.Type] = append(levelTypes[t.Type], level.Key)
			if t.MediaClass == core.MediaClassMusic {
				musicLevels[t.MediaRole] = append(musicLevels[t.MediaRole], level.Key)
			}
		}
	}
	return pluginitems.TitleRankPolicy{Viewer: policy, ViewerID: viewerID, Decl: rec.Decl, LevelTypes: levelTypes, MusicLevels: musicLevels, SaferPlexRating: q.Filter.SaferPlexRating}
}

// PublishViewerShelfAdmission refreshes the stored projection for a policy
// writer. Browse uses the same kind mapping and compiled SQL predicate.
func (c *KindCatalog) PublishViewerShelfAdmission(ctx context.Context, lib core.Library, viewer int64, policy libraryfilter.PluginTitlePolicy) error {
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return err
	}
	source, err := c.collectionSourceLibrary(ctx, lib, rec)
	if err != nil {
		return err
	}
	libraryPolicy, err := c.items.LibraryPolicy(ctx, source)
	if err != nil {
		return err
	}
	rank := pluginTitleRankPolicy(rec, lib, frontend.ItemQuery{}, policy, viewer)
	rank.LibraryPolicy = libraryPolicy
	if lib.Source == core.LibraryCollection {
		rank.CollectionID = lib.CollectionID
		rank.ScopePolicy, err = c.items.CompilePolicy(ctx, rec.LibraryID, lib.Rules, lib.VisibilityDefault)
		if err != nil {
			return err
		}
	}
	return c.items.PublishShelfAdmission(ctx, viewer, rec.LibraryID, lib.ID, rank)
}

// CollectionCardRank compiles the same viewer predicates as a plugin title page.
// Its caller probes plugin_items by the saved member's item reference.
func (c *KindCatalog) CollectionCardRank(ctx context.Context, lib core.Library, policy libraryfilter.PluginTitlePolicy) (string, []any, error) {
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return "", nil, err
	}
	return c.items.CollectionCardRank(ctx, pluginTitleRankPolicy(rec, lib, frontend.ItemQuery{}, policy, core.CatalogViewerID(ctx)))
}

func (c *KindCatalog) CollectionCardLibraryPolicy(ctx context.Context, lib core.Library) (string, []any, error) {
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return "", nil, err
	}
	lib.ID = rec.LibraryID
	return c.items.CollectionCardLibraryPolicy(ctx, lib)
}
