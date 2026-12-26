package app

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func (a *App) studioArtworkRows(ctx context.Context, keys []core.RatingKey, facts core.TitleFacts) (map[core.RatingKey]core.Title, error) {
	return a.catalog.ArtworkRows(ctx, keys, facts|a.overlays.ArtworkRowFacts(ctx))
}

func (a *App) refreshArtworkAccess(ctx context.Context, req frontend.ArtworkRequest) (context.Context, *core.User, error) {
	viewer, err := a.users.PolicyUser(ctx, req.Viewer.ID)
	if err != nil {
		return ctx, nil, err
	}
	if req.Viewer.Delegated {
		viewer.Delegated, viewer.IsOwner = true, false
	}
	local := frontend.LocalMovieArtworkAllowed(ctx, req.Viewer, req.Item)
	ctx = frontend.WithFreshArtworkRows(core.WithCatalogViewer(ctx, viewer))
	if local {
		// Rebuild the request's local-library admission using current access.
		keys := []core.RatingKey{req.Item}
		var titles map[core.RatingKey]core.Title
		if protocol := titleProtocol(ctx); protocol != "" {
			titles, err = a.readViewerLocalMovies(ctx, protocol, viewer, keys)
		} else {
			titles, err = a.viewerLocalMovies(ctx, viewer, keys)
		}
		if err != nil {
			return ctx, nil, err
		}
		title, ok := titles[req.Item]
		if !ok {
			return ctx, nil, core.ErrNotFound
		}
		frontend.ArtworkRowsFrom(ctx).AdmitLocalMovie(viewer.ID, title)
	}
	return ctx, viewer, nil
}

// newSharedArtwork composes domain services without constructing a protocol server.
func (a *App) newSharedArtwork(ctx context.Context) (*artworkservice.Source, func()) {
	now := parityClock()
	if now == nil {
		now = time.Now
	}
	imageURL := a.tmdb.ImageURLFunc()
	paletteDB := a.db
	if a.spikeLibrary != nil {
		imageURL = func(path, size string) string { return "https://image.tmdb.org/t/p/" + size + path }
		paletteDB = nil
	}
	var images *artworkservice.RemoteCache
	if a.images != nil {
		images = artworkservice.NewBackedRemoteCache(a.images)
	} else {
		images = artworkservice.NewRemoteCache(128<<20, egress.Client(egress.CapMetadata, 20*time.Second))
	}
	var workers sync.WaitGroup
	queue := artworkservice.NewQueue(perftrace.WithOrigin(ctx, "artwork palettes"), &workers, 2, 512)
	a.artworkIdle = append(a.artworkIdle, queue.Idle)
	collections := a.discoveryPersonal.ReviewCollections(a.collections)
	var collectionArt artworkservice.CollectionArt
	if art, ok := collections.(artworkservice.CollectionArt); ok {
		collectionArt = art
	}
	palettes := artworkservice.NewPaletteCache(paletteDB, queue.Submit, now, a.log, func(ctx context.Context, key core.RatingKey, path string) (artworkservice.Palette, error) {
		return artworkservice.ComputeItemPalette(artwork.CachedArtworkOnly(ctx), images, imageURL, key, path, now(), collectionArt)
	})
	palettes.PluginArtwork = a.readPluginArtworkForPlugin
	visibility := experienceVisibility(a.safety, a.catalog.StoredTitle, func(ctx context.Context, titles []core.Title) []core.Title {
		if a.availability == nil {
			return titles
		}
		return a.availability.FilterDiscovery(ctx, titles)
	}, func() []*core.PlaySession {
		if a.playback == nil {
			return nil
		}
		return a.playback.OpenSessions()
	}, []experience.Library{{ID: 1, Type: core.TypeMovie}, {ID: 2, Type: core.TypeShow}})
	source := &artworkservice.Source{Keep: a.keepArtwork, ManualArtworkDB: a.db, ManualArtworkChanged: a.catalog.CatalogueSourcesChanged, OrderedPosters: func() bool { return len(a.cfg.Read().Posters.Order) > 0 }, OwnerEnabled: func() bool { enabled := a.cfg.Read().Posters.OwnerEnabled; return enabled == nil || *enabled }, PosterGen: func() uint64 { return a.cfg.Read().Posters.Generation }, Assets: &artwork.LocalAssets{}, AssetFolder: func() string { return a.cfg.Read().Posters.AssetFolder }, OwnerDir: filepath.Join(a.opts.DataDir, "artwork", "owner"), Catalog: pluginArtworkTitles{catalog: a.catalog, app: a}, Collections: collections, Playlists: a.playlists, Visibility: visibility, Discovery: a.discoveryFeatures.Frontend(), Images: images, ImageURL: imageURL, Palettes: palettes, Now: now, Raster: artwork.NewSVGRasterizer()}
	source.PrepareTitlePolicy = surfaceViewerPolicy{app: a}.PrepareVisibilityEvidence
	source.RefreshArtworkAccess = a.refreshArtworkAccess
	if a.collections != nil {
		source.CollectionCards = a.collections.CollectionCardHeaders
	}
	if a.livetv != nil {
		source.LiveTV = a.livetv
		source.GuideArtwork = a.catalog.GuideArtwork
	}
	if a.spikeLibrary != nil {
		source.Catalog, _ = a.spikeLibrary.Catalog().(core.StoredTitleLookup)
		source.Collections = a.spikeLibrary.Collections()
		source.Playlists = a.spikeLibrary.Playlists()
		source.Visibility = experienceVisibility(a.safety, nil, nil, a.spikeLibrary.Playback().Sessions, serverLibraries(a.spikeLibrary != nil))
	} else {
		source.PersonalItem = a.sharedPersonalArtworkItem
		source.PersonalPoster = a.readPersonalPoster
	}
	if a.episodeorder != nil {
		source.VirtualSeason = a.episodeorder.CachedVirtualSeason
	}
	if a.opts.urlImages != nil {
		source.URLImages = a.opts.urlImages
	} else if a.images != nil {
		source.URLImages = a.images
	}
	source.PluginItem = a.sharedPluginArtworkItem
	source.LibraryLiveThumb = func(ctx context.Context, viewer *core.Viewer, viewID string, path string) (string, error) {
		return surfaceLibraryLive{app: a}.AuthorizeLibraryLiveThumb(ctx, viewer, viewID, path)
	}
	source.PluginImage = pluginImages{app: a}.AuthorizePluginImage
	source.PluginArtworkURL = a.readPluginArtworkURL
	source.PluginItemArtwork = a.readPluginArtworkForPlugin
	source.ViewerAvatar = func(ctx context.Context, viewer *core.Viewer) ([]byte, string, error) {
		if viewer != nil && strings.HasPrefix(viewer.Thumb, "/ether/api/profile-photo/") {
			_, tag, _ := strings.Cut(strings.TrimPrefix(viewer.Thumb, "/ether/api/profile-photo/"), "/")
			data, err := a.users.ProfilePhoto(ctx, viewer.ID, tag)
			return data, "image/png", err
		}
		if viewer == nil || viewer.ID <= 0 || viewer.PlexID <= 0 || strings.TrimSpace(viewer.Thumb) == "" {
			return nil, "", core.ErrNotFound
		}
		token := ""
		if a.cfg != nil {
			token = strings.TrimSpace(a.cfg.Read().Plex.Token)
		}
		return a.cachedPlexAvatar(ctx, token, viewer.Thumb)
	}
	source.DefaultLanguage = func() string {
		if a.cfg != nil {
			return a.cfg.Read().Catalog.Language
		}
		return ""
	}
	variants := artworkservice.NewVariantsQueue(ctx, a.tmdb.CachedArtworkVariants, a.tmdb.ArtworkVariants)
	pluginCache := newPluginVariantsCache()
	pluginVariants := artworkservice.NewVariantsQueue(ctx,
		func(title *core.Title, _ string) (*frontend.ArtworkImages, bool) {
			if title == nil {
				return nil, false
			}
			return pluginCache.get(title.Key, now())
		},
		func(fetchCtx context.Context, title *core.Title, _ string) (*frontend.ArtworkImages, error) {
			if title == nil {
				return nil, nil
			}
			got := a.fetchExternalArtworkVariants(fetchCtx, title)
			pluginCache.put(title.Key, got, now())
			return got, nil
		},
	)
	source.Variants = func(title *core.Title, language string) (*frontend.ArtworkImages, bool) {
		var out *frontend.ArtworkImages
		ready := false
		if a.catalog.TMDBConfigured() && hasTMDBArtwork(title) {
			if img, ok := variants.Get(title, language); ok {
				out, ready = img, true
			}
		}
		if title != nil && len(a.externalImageMetadataSources()) > 0 {
			if img, ok := pluginVariants.Get(title, ""); ok {
				out = mergeArtworkImages(out, img)
				if out != nil {
					ready = true
				}
			}
		}
		return out, ready
	}
	source.CachedVariants = func(title *core.Title, language string) (*frontend.ArtworkImages, bool) {
		var out *frontend.ArtworkImages
		ready := false
		if a.catalog.TMDBConfigured() && hasTMDBArtwork(title) {
			if img, ok := a.tmdb.CachedArtworkVariants(title, language); ok {
				out, ready = img, true
			}
		}
		if title != nil && len(a.externalImageMetadataSources()) > 0 {
			if img, ok := pluginCache.get(title.Key, now()); ok {
				out = mergeArtworkImages(out, img)
				if out != nil {
					ready = true
				}
			}
		}
		return out, ready
	}
	source.Generated = a.titlePosters()
	source.Collages = &artworkservice.LibraryCollageCache{Dir: filepath.Join(a.localCacheRoot(), "library-collages")}
	// source.Read binds a copy of source: everything Read uses is set above.
	metadata := artworkservice.NewMetadataQueue(ctx, a.db, a.users.ActiveUser, func(ctx context.Context, req frontend.ArtworkRequest, img frontend.Image, transform frontend.ArtworkTransform) ([]byte, string, error) {
		if a.fixtureClock() == nil || a.isPersonalLocalKey(req.Item) {
			ctx = artwork.CachedArtworkOnly(ctx)
		}
		return source.Read(ctx, req, img, transform)
	})
	if a.spikeLibrary == nil && a.availability != nil {
		metadata.BatchVisibility(*source)
	}
	if a.images != nil {
		metadata.RememberHashes = a.images.RememberHashes
	}
	if a.spikeLibrary == nil {
		// Search and list hits with no row keep their artwork facts in
		// memory: a search page writes nothing.
		persists := func(ctx context.Context, key core.RatingKey) bool {
			if key.IsPluginKey() || a.isPersonalLocalKey(key) {
				return false
			}
			return a.catalog.PersistsArtwork(ctx, key)
		}
		metadata.PersistFor(persists)
		metadata.PersistBatchFor(func(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]bool {
			out := make(map[core.RatingKey]bool, len(keys))
			nonPlugin := make([]core.RatingKey, 0, len(keys))
			for _, k := range keys {
				if k.IsPluginKey() || a.isPersonalLocalKey(k) {
					out[k] = false
				} else {
					nonPlugin = append(nonPlugin, k)
				}
			}
			for k, v := range a.catalog.PersistsArtworkMany(ctx, nonPlugin) {
				out[k] = v
			}
			return out
		})
		palettes.PersistFor(persists)
	}
	a.artworkIdle = append(a.artworkIdle, metadata.Idle)
	source.Metadata = metadata.Get
	source.BindMetadata(metadata)
	return source, func() { variants.Wait(); pluginVariants.Wait(); metadata.Wait(); workers.Wait() }
}

func (a *App) sharedPluginArtworkItem(ctx context.Context, viewer *core.User, _ core.Device, key core.RatingKey) (*core.Title, []frontend.Image, error) {
	if a == nil || viewer == nil || !key.IsPluginKey() {
		return nil, nil, core.ErrUnauthorized
	}
	active := viewer
	if a.users != nil {
		resolved, err := a.users.PolicyUser(ctx, viewer.ID)
		if err != nil || resolved == nil || resolved.ID != viewer.ID {
			return nil, nil, core.ErrUnauthorized
		}
		active = resolved
	}
	if a.pluginsRT == nil || a.pluginsRT.kindCatalog == nil {
		return nil, nil, core.ErrNotFound
	}
	piv, err := a.pluginsRT.kindCatalog.Item(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	if !a.pluginLibraryGrantsItem(ctx, a.pluginsRT.kindCatalog, active, piv) || !experience.TitleAllowedContext(ctx, a.safety, active, &piv.Title) {
		return nil, nil, core.ErrNotFound
	}
	t := piv.Title
	return &t, piv.Images, nil
}

func (a *App) readPluginArtworkURL(ctx context.Context, libraryID core.LibraryID, rawURL string) ([]byte, string, error) {
	if a.libraries == nil {
		return nil, "", core.ErrNotAvailable
	}
	library, err := a.libraries.Get(ctx, libraryID)
	if err != nil || library.PluginID == "" {
		return nil, "", core.ErrNotFound
	}
	if ref, ok := strings.CutPrefix(rawURL, core.KindArtworkBlobPrefix); ok {
		return a.readPluginArtworkBlob(ctx, library, ref)
	}
	return a.readPluginArtworkForPlugin(ctx, library.PluginID, rawURL)
}

func (a *App) readPluginArtworkBlob(ctx context.Context, lib core.Library, ref string) ([]byte, string, error) {
	if a.pluginsRT == nil || a.pluginsRT.mgr == nil {
		return nil, "", core.ErrNotFound
	}
	rec, err := a.pluginsRT.mgr.Get(ctx, lib.PluginID)
	if err != nil || !rec.Enabled || !rec.Manifest.HasCapability(plugins.CapCatalogProvider) {
		return nil, "", core.ErrNotFound
	}
	var source io.ReadSeekCloser
	if strings.HasPrefix(ref, blobcache.DurableRefPrefix) {
		source, err = a.pluginsRT.mgr.HostFor(lib.PluginID).CacheOpen(ctx, ref)
	} else {
		if a.pluginsRT.blobcache == nil || a.pluginsRT.kindCatalog == nil || !a.pluginsRT.kindCatalog.OwnsCacheLibrary(lib.PluginID, lib.Key) {
			return nil, "", core.ErrNotFound
		}
		source, err = a.pluginsRT.blobcache.Namespace(lib.Key, blobcache.Quota{}).Open(blobcache.Ref(ref))
	}
	if err != nil {
		return nil, "", core.ErrNotFound
	}
	defer source.Close()
	data, err := io.ReadAll(io.LimitReader(source, artworkservice.MaxImageBytes+1))
	if err != nil || len(data) > artworkservice.MaxImageBytes || ctx.Err() != nil {
		return nil, "", core.ErrNotAvailable
	}
	ct, err := artwork.PluginRasterType(data)
	if err != nil {
		return nil, "", core.ErrNotFound
	}
	return data, ct, nil
}

func (a *App) readPluginArtworkForPlugin(ctx context.Context, pluginID, rawURL string) ([]byte, string, error) {
	if a.images == nil || a.pluginsRT == nil || a.pluginsRT.mgr == nil {
		return nil, "", core.ErrNotAvailable
	}
	scope, authorize, err := a.pluginsRT.mgr.ArtworkNetworkPolicy(ctx, pluginID, rawURL)
	if err != nil {
		return nil, "", err
	}
	// The app's injected image reader can supply fixture images for unsigned URLs.
	if a.opts.urlImages != nil && !plugins.HasQuerySecret(rawURL) {
		u, err := url.Parse(rawURL)
		if err != nil {
			return nil, "", err
		}
		if _, err := authorize(ctx, u); err != nil {
			return nil, "", err
		}
		return a.opts.urlImages.GetUntrustedURL(ctx, rawURL)
	}
	ctx = artwork.WithRemoteSource(ctx, pluginID)
	if plugins.HasQuerySecret(rawURL) {
		return a.images.GetPluginArtworkURL(ctx, rawURL, scope, authorize, func(base http.RoundTripper) http.RoundTripper {
			return a.pluginsRT.mgr.QuerySecretTransport(pluginID, base)
		})
	}
	return a.images.GetPluginArtworkURL(ctx, rawURL, scope, authorize)
}

// serverLibraries preserves the canonical section IDs/order without a Plex server.
func serverLibraries(testLibraryRunning bool) []experience.Library {
	out := []experience.Library{{ID: 1, Name: "Movies", Type: core.TypeMovie}}
	if !testLibraryRunning {
		out = append(out, experience.Library{ID: 2, Name: "TV Shows", Type: core.TypeShow})
	}
	return out
}

// titlePosters draws Ether's generated poster for a title with no artwork.
// It draws only type, so it needs no image source; its disk cache keeps
// each title's image, so a page of fallbacks is drawn once.
func (a *App) titlePosters() *artwork.Renderer {
	a.titlePosterOnce.Do(func() {
		dir := ""
		if a.opts.DataDir != "" {
			dir = filepath.Join(a.localCacheRoot(), "title-posters")
		}
		a.titlePosterRenderer = artwork.NewRenderer(nil, dir, a.log.With("component", "artwork"))
	})
	return a.titlePosterRenderer
}

// pluginArtworkTitles lets the shared artwork reader find plugin library
// items, whose keys are not in the catalogue. The viewer's grant for the
// image was issued by the experience layer, which already applied library
// access to the item.
type pluginArtworkTitles struct {
	catalog core.StoredTitleLookup
	app     *App
}

func (p pluginArtworkTitles) StoredShowArtworkParents(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	catalog, ok := p.catalog.(interface {
		StoredShowArtworkParents(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	})
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return catalog.StoredShowArtworkParents(ctx, keys)
}

// pluginArtworkTitlePageKey carries the plugin titles a page already read in
// one batch. A key the batch read but may not show maps to nil.
type pluginArtworkTitlePageKey struct{}

func withPluginArtworkTitlePage(ctx context.Context, titles map[core.RatingKey]*core.Title) context.Context {
	if len(titles) == 0 {
		return ctx
	}
	if prior, ok := ctx.Value(pluginArtworkTitlePageKey{}).(map[core.RatingKey]*core.Title); ok {
		merged := make(map[core.RatingKey]*core.Title, len(prior)+len(titles))
		maps.Copy(merged, prior)
		maps.Copy(merged, titles)
		titles = merged
	}
	return context.WithValue(ctx, pluginArtworkTitlePageKey{}, titles)
}

func (p pluginArtworkTitles) StoredTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if key.IsPluginKey() {
		if page, ok := ctx.Value(pluginArtworkTitlePageKey{}).(map[core.RatingKey]*core.Title); ok {
			if t, read := page[key]; read {
				if t == nil {
					return nil, core.ErrNotFound
				}
				title := *t
				return &title, nil
			}
		}
		if p.app == nil || p.app.pluginsRT == nil || p.app.pluginsRT.kindCatalog == nil {
			return nil, core.ErrNotFound
		}
		piv, err := p.app.pluginsRT.kindCatalog.Item(ctx, key)
		if err != nil {
			return nil, err
		}
		t := piv.Title
		return &t, nil
	}
	if p.app != nil && p.app.isPersonalLocalKey(key) {
		return p.app.personalStoredTitle(ctx, key)
	}
	return p.catalog.StoredTitle(ctx, key)
}

func (p pluginArtworkTitles) TitledBackdrop(ctx context.Context, key core.RatingKey) (string, string) {
	if key.IsPluginKey() || (p.app != nil && p.app.isPersonalLocalKey(key)) {
		return "", ""
	}
	if lookup, ok := p.catalog.(interface {
		TitledBackdrop(context.Context, core.RatingKey) (string, string)
	}); ok {
		return lookup.TitledBackdrop(ctx, key)
	}
	return "", ""
}
