package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/llm"
)

var testImagesHTTP *http.Client

// collectionOptions wires the collection engine: TMDB for sources and
// lookups, the image store and poster renderer, catalogue/Trakt settings,
// and an LLM client for the natural-language generator that follows
// config edits.
func (a *App) collectionOptions(cfg config.Config) []collections.Option {
	dataDir := a.opts.DataDir
	var lockedBudget *int64
	if raw, present := os.LookupEnv("ETHER_ARTWORK_BUDGET_BYTES"); present {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil && value >= 0 && value <= 1<<50 {
			lockedBudget = &value
		} else {
			a.log.Warn("invalid ETHER_ARTWORK_BUDGET_BYTES", "expected", "0 to 1125899906842624")
		}
	}
	a.images = artwork.NewImages(artwork.ImagesOptions{
		Database: a.db, PackDir: filepath.Join(dataDir, "artwork", "vault"),
		LegacyDir: filepath.Join(dataDir, "cache", "images"),
		Node:      a.cacheNodeID(), LockedBudget: lockedBudget,
		DiskUsage:              func() (int64, int64, error) { return datafs.Usage(dataDir) },
		HTTPClient:             testImagesHTTP,
		MediUXFixtureTransport: a.opts.fixtureMediUXTransport,
		ImageURL:               a.tmdb.ImageURLFunc(),
		Logger:                 a.log.With("component", "images"),
		Posters:                func() config.Posters { return a.cfg.Read().Posters },
		GeneratedPoster:        a.generatedPosterFallback,
		OtherPoster:            a.readRegisteredPoster,
		PluginItemArtwork:      a.readPluginArtworkForPlugin,
		PosterVariants: func(ctx context.Context, title *core.Title, language string) (*core.ArtworkImages, error) {
			if !a.catalog.TMDBConfigured() || !hasTMDBArtwork(title) {
				return nil, nil
			}
			return a.tmdb.ArtworkVariants(ctx, title, language)
		},
		Now: parityClock(),
	})
	a.closers = append(a.closers, a.images.Close)
	memberArt := collectionMemberArtwork{app: a}
	renderer := artwork.NewRenderer(memberArt, filepath.Join(dataDir, "cache", "posters"), a.log.With("component", "artwork"))
	chat := llm.NewClient(llm.ClientOptions{Health: &a.llmHealth, Config: cfg.LLM, Logger: a.log.With("component", "llm")})
	a.cfg.Subscribe(func(c config.Config) { chat.UpdateConfig(c.LLM) })
	return append([]collections.Option{
		collections.WithTMDB(a.tmdb),
		collections.WithArtwork(renderer, a.images),
		collections.WithPluginCatalog(appPluginCatalog{app: a}),
		collections.WithPluginMemberAccess(a.collectionPluginMemberAccess),
		collections.WithPluginCardPolicy(a.collectionCardPluginPolicy),
		collections.WithPluginMemberPoster(func(ctx context.Context, key core.RatingKey) string {
			_, _, img, err := memberArt.pluginPoster(ctx, key)
			if err != nil {
				return ""
			}
			return collectionPluginArtPrefix + key.String() + ":" + img.Tag
		}),
		collections.WithCatalogConfig(func() config.Catalog { return a.cfg.Read().Catalog }),
		collections.WithTraktConfig(func() config.Trakt { return a.cfg.Read().Trakt }),
		collections.WithSealer(a.cfg),
		collections.WithLLM(chat),
		collections.WithUserAgent(httpclient.FormatUserAgent(a.opts.Version)),
		collections.WithOnRebuilt(a.onCollectionRebuilt),
		collections.WithScopeMembers(a.collectionScopeMembers),
	}, parityCollectionOptions()...)
}

func (a *App) collectionPluginMemberAccess(ctx context.Context, user *core.User, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	if a.pluginsRT == nil || a.pluginsRT.kindCatalog == nil {
		return nil, nil
	}
	ctx = core.WithCatalogViewer(core.WithNoContainerExpand(ctx), user)
	catalog := a.pluginsRT.kindCatalog
	views, err := catalog.ItemsMany(ctx, keys)
	if err != nil {
		return nil, err
	}
	for key, view := range views {
		if !experience.TitleAllowedContext(ctx, a.safety, user, &view.Title) {
			delete(views, key)
		}
	}
	return a.pluginLibraryGrants(ctx, catalog, user, views), nil
}

// collectionMemberArtwork handles image references recorded from authorized
// plugin members. The renderer continues to use the usual TMDB image store
// for catalogue titles.
type collectionMemberArtwork struct{ app *App }

const collectionPluginArtPrefix = "collection-plugin-art:"

func (s collectionMemberArtwork) Get(ctx context.Context, path string, width int) ([]byte, string, error) {
	ref, plugin := strings.CutPrefix(path, collectionPluginArtPrefix)
	if !plugin {
		return s.app.images.Get(ctx, path, width)
	}
	raw, tag, ok := strings.Cut(ref, ":")
	key, err := core.ParseRatingKey(raw)
	if !ok || err != nil || !key.IsPluginKey() {
		return nil, "", artwork.ErrInvalidPath
	}
	source, req, image, err := s.pluginPoster(ctx, key)
	if err != nil {
		return nil, "", err
	}
	if image.Tag != tag {
		return nil, "", artwork.ErrNotFound
	}
	return source.Read(ctx, req, image, frontend.ArtworkTransform{Width: width})
}

func (s collectionMemberArtwork) pluginPoster(ctx context.Context, key core.RatingKey) (frontend.Artwork, frontend.ArtworkRequest, frontend.Image, error) {
	if s.app.frontends == nil || s.app.frontends.velaExperience == nil || s.app.frontends.velaExperience.artwork == nil {
		return nil, frontend.ArtworkRequest{}, frontend.Image{}, artwork.ErrNotFound
	}
	owner, err := s.app.users.Owner(ctx)
	if err != nil || owner == nil {
		return nil, frontend.ArtworkRequest{}, frontend.Image{}, artwork.ErrNotFound
	}
	source := s.app.frontends.velaExperience.artwork
	req := frontend.ArtworkRequest{Viewer: owner, Item: key}
	images, _, err := source.List(frontend.WithoutArtworkMetadata(ctx), req)
	if err != nil {
		return nil, req, frontend.Image{}, err
	}
	for _, img := range images {
		if img.Kind == frontend.ImagePoster || img.Kind == frontend.ImageThumb {
			return source, req, img, nil
		}
	}
	return nil, req, frontend.Image{}, artwork.ErrNotFound
}

func (a *App) collectionScopeMembers(ctx context.Context, id core.LibraryID, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	if a.libraries == nil {
		return nil, core.ErrNotAvailable
	}
	lib, err := a.libraries.Get(ctx, id)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if lib.IsPluginBacked() {
		return a.pluginTitlesInLibrary(core.WithoutCatalogViewer(ctx), lib, keys, false)
	}
	if lib.Source != core.LibraryBuiltin && lib.Source != core.LibraryCatalog && lib.Source != core.LibraryCollection {
		return nil, nil
	}
	if lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
		return nil, nil
	}
	return a.catalog.TitlesInFilter(core.WithoutCatalogViewer(ctx), libraryScopeFilter(lib, core.Filter{}), keys)
}

func (a *App) collectionCardPluginPolicy(ctx context.Context, viewer *core.User) (string, []any, error) {
	if a.pluginsRT == nil || a.pluginsRT.kindCatalog == nil {
		return "0=1", nil, nil
	}
	adapter := a.pluginsRT.kindCatalog
	libs, err := adapter.Libraries(ctx)
	if err != nil {
		return "", nil, err
	}
	published := func(lib core.Library) bool {
		if app := core.LiveApp(ctx); app != "" {
			_, _, ok := presentLibraryForProtocol(lib.Present, core.Protocol(app), adapter.RootMediaType(ctx, lib))
			return ok
		}
		return true
	}
	policy := (surfaceViewerPolicy{app: a}).PluginTitleCataloguePolicy(viewer)
	policy.RatingCap = viewer.MaxContentRating
	if a.safety != nil {
		policy.BlockedGenres, _ = a.safety.BrowseBlocks(viewer)
		policy.Movie = a.safety.BrowseShareFilter(viewer, core.TypeMovie)
		policy.Show = a.safety.BrowseShareFilter(viewer, core.TypeShow)
	}
	var clauses []string
	var args []any
	for _, lib := range libs {
		if lib.Source != core.LibraryPlugin || lib.Hidden || !adapter.IsPluginLibraryActive(ctx, lib) {
			continue
		}
		libraryVisible, visibilityArgs, err := adapter.CollectionCardLibraryPolicy(ctx, lib)
		if err != nil {
			return "", nil, err
		}
		var grants []string
		var grantArgs []any
		if viewer.IsOwner || viewer.AllowsLibrary(lib.ID) && published(lib) {
			grants = append(grants, "1=1")
		} else {
			for _, grant := range libs {
				if grant.Source != core.LibraryCollection || grant.CollectionID <= 0 || grant.Hidden ||
					grant.PluginID != lib.PluginID || grant.KindKey != lib.KindKey ||
					!viewer.AllowsLibrary(grant.ID) || !published(grant) {
					continue
				}
				grantVisible, bind, err := adapter.CollectionCardLibraryPolicy(core.WithDiscoverabilityRules(ctx), grant)
				if err != nil {
					return "", nil, err
				}
				grantMember, grantArg := a.collections.SharedPluginGrantMemberExists(grant.CollectionID, "i", "p")
				grants = append(grants, "("+grantVisible+" AND "+grantMember+")")
				grantArgs = append(grantArgs, bind...)
				grantArgs = append(grantArgs, grantArg)
			}
		}
		if len(grants) == 0 {
			continue
		}
		rank, bind, err := adapter.CollectionCardRank(ctx, lib, policy)
		if err != nil {
			return "", nil, err
		}
		clauses = append(clauses, "(i.library_id=? AND ("+libraryVisible+") AND ("+strings.Join(grants, " OR ")+") AND ("+rank+"))")
		args = append(args, lib.ID)
		args = append(args, visibilityArgs...)
		args = append(args, grantArgs...)
		args = append(args, bind...)
	}
	if len(clauses) == 0 {
		return "0=1", nil, nil
	}
	return "(" + strings.Join(clauses, " OR ") + ")", args, nil
}
