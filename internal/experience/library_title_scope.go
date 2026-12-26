package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

type libraryTitleScopeKey struct{ service *Service }

type libraryTitleProof struct {
	viewer *core.User
	libs   map[core.RatingKey]core.Library
}

// BindLibraryTitleScope adds catalog library admission to a surface's visibility.
// Only viewers with library grants need a membership read.
func BindLibraryTitleScope(vis Visibility, deps ServiceDeps) Visibility {
	s := &Service{d: deps}
	key := libraryTitleScopeKey{s}
	vis.PrepareTitleScope = func(ctx context.Context, u *core.User, titles []core.Title) context.Context {
		if !frontend.LibraryRestricted(u) {
			return ctx
		}
		if len(titles) == 0 {
			return context.WithValue(ctx, key, libraryTitleProof{viewer: u})
		}
		ctx = core.WithCatalogViewer(ctx, u)
		if !reqmemo.Active(ctx) {
			ctx = reqmemo.With(ctx)
		}
		libs := make(map[core.RatingKey]core.Library, len(titles))
		s.readLibraryAdmissionBatch(ctx, u, titles, builtinTitleSection, s.d.ParentTitles, func(key core.RatingKey, lib core.Library) {
			libs[key] = lib
		})

		// Local personal titles carry their registered library on their stored
		// row. Plugin keys require the catalog's authoritative item mapping.
		var pluginKeys []core.RatingKey
		for _, title := range titles {
			if title.Key.IsPluginKey() {
				pluginKeys = append(pluginKeys, title.Key)
			}
		}
		if s.d.PluginLibraries != nil {
			if len(pluginKeys) > 0 {
				if items, err := s.d.PluginLibraries.ItemsMany(ctx, pluginKeys); err == nil {
					for k, allowed := range s.allowedPluginViews(ctx, u, items, nil) {
						if allowed {
							libs[k] = items[k].Library
						}
					}
				}
			}
			published := map[core.LibraryID]bool{}
			for _, title := range titles {
				if !title.Key.IsLocalPersonalKey() || title.LibraryID <= 0 {
					continue
				}
				ok, checked := published[title.LibraryID]
				if !checked {
					ok = s.localPersonalLibraryAllowed(ctx, u, title.LibraryID)
					published[title.LibraryID] = ok
				}
				if ok {
					libs[title.Key] = core.Library{ID: title.LibraryID}
				}
			}
		}
		return context.WithValue(ctx, key, libraryTitleProof{u, libs})
	}
	prepare := vis.PrepareTitleScope
	vis.TitleScope = func(ctx context.Context, u *core.User, t *core.Title) (context.Context, bool) {
		proof, ready := ctx.Value(key).(libraryTitleProof)
		if !ready || proof.viewer != u {
			ctx = prepare(ctx, u, []core.Title{*t})
			proof, _ = ctx.Value(key).(libraryTitleProof)
		}
		lib, ok := proof.libs[t.Key]
		if ok && (lib.ArrBacked() || lib.FolderOnly()) {
			if _, scoped := core.LibraryVisibilityScope(ctx); !scoped {
				ctx = core.WithLibraryVisibilityScope(ctx, s.libraryBrowseFilter(ctx, u, lib, core.Filter{}))
			}
		}
		return ctx, ok
	}
	return vis
}

func builtinTitleSection(kind core.MediaType) (int, bool) {
	switch kind {
	case core.TypeMovie:
		return int(core.LibraryMovies), true
	case core.TypeShow, core.TypeSeason, core.TypeEpisode:
		return int(core.LibraryShows), true
	default:
		return 0, false
	}
}
