package adapters

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

func (c *KindCatalog) ProjectedBrowsePredicate(ctx context.Context, lib core.Library, _ frontend.ItemQuery, policy *libraryfilter.Filter, oldest, upcoming time.Time) (experience.ProjectedPluginPredicate, bool) {
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil || len(rec.Decl.Levels) != 1 {
		return experience.ProjectedPluginPredicate{}, false
	}
	typ := pluginitems.Project(core.KindItem{Level: rec.Decl.Levels[0].Key}, rec.Decl, lib.Present).Type
	keys := []string{}
	for _, f := range rec.Decl.Fields {
		switch f.Key {
		case "genre", "genres", "tags", "tag":
			if !f.Indexed || (f.Type != "string" && f.Type != "strings" && f.Type != "enum") {
				keys = nil
				break
			}
			keys = append(keys, f.Key)
		}
		if keys == nil {
			break
		}
	}
	if len(keys) == 0 && len(rec.Decl.Browse.Facets) > 0 {
		keys = nil // The projector may use additional facets as genres.
	}
	where, args, ok := c.items.ProjectedBrowseVisibility(policy, typ, keys)
	rule := experience.ProjectedPluginPredicate{Where: where, Args: args}
	if typ == core.TypeMovie {
		rule.Oldest, rule.Upcoming = oldest, upcoming
	}
	return rule, ok
}

// CompilePluginListing applies the same per-level projected policy used by
// ranked browse, including owner includes and typed share rules.
func (c *KindCatalog) CompilePluginListing(ctx context.Context, lib core.Library, q frontend.ItemQuery, policy libraryfilter.PluginTitlePolicy) (experience.ProjectedPluginPredicate, bool) {
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return experience.ProjectedPluginPredicate{}, false
	}
	q.Filter.SaferPlexRating = q.Filter.SaferPlexRating || core.PlexSaferRating(ctx)
	rank := pluginTitleRankPolicy(rec, lib, q, policy, core.CatalogViewerID(ctx))
	where, args := c.items.ProjectedListingVisibility(ctx, rank, lib.CollectionID > 0)
	return experience.ProjectedPluginPredicate{Where: where, Args: args, Complete: true}, true
}

// PluginLibraryReleaseBoundary also scopes plugin-backed collections to the
// store that supplies their items.
func (c *KindCatalog) PluginLibraryReleaseBoundary(ctx context.Context, lib core.Library, oldest, upcoming time.Time) (int64, int64, error) {
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return 0, 0, err
	}
	return c.items.PluginBrowseReleaseBoundary(ctx, rec.LibraryID, oldest, upcoming)
}
