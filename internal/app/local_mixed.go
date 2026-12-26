package app

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/localmedia"
	_ "github.com/braedonsaunders/ether/internal/localmix"
)

// BrowseMixedTitleRank serves the unfiltered top-level title comparator from
// both stored sources. Other catalogue predicates keep the normal browse path.
func (l localPersonalAdapter) BrowseMixedTitleRank(ctx context.Context, viewer *core.User, lib core.Library, q frontend.ItemQuery) (core.Page, bool, error) {
	if l.app == nil || l.app.catalog == nil || viewer == nil || !viewer.IsOwner || q.Recursive ||
		(q.Sort != core.SortTitle && q.Sort != core.SortIndex) || q.Watched != nil || q.Favorite != nil ||
		(q.Limit <= 0 && q.AdjacentTo == 0) || q.Limit > 5000 ||
		q.Level != "" || q.Role != "" || q.Season != nil || q.FilterByProviderIDs || q.CollectionKey != 0 || q.Resumable {
		return core.Page{}, false, nil
	}
	plain := q.Filter
	plain.CatalogueSources = nil
	// The rank is restricted to owners with no rating cap or share rules.
	plain.SaferPlexRating = false
	mediaType := plain.Type
	switch mediaType {
	case "", core.TypeMovie, core.TypeShow:
		plain.Type = ""
	default:
		return core.Page{}, false, nil
	}
	// AllowsLocalTitleRanks below checks the projected library rules.
	plain.ExtraRules, plain.ExtraFallback = nil, ""
	if plain.TabFallback == "show" {
		plain.TabFallback = ""
	}
	if !reflect.DeepEqual(plain, core.Filter{}) {
		return core.Page{}, false, nil
	}
	if len(q.Filter.CatalogueSources) != 1 || q.Filter.CatalogueSources[0] != core.LocalCatalogueSource(lib.ID) {
		return core.Page{}, false, nil
	}
	ctx = l.withApp(ctx)
	active, _, err := l.app.authorizePersonalLibrary(ctx, viewer, lib.ID, false, false)
	if err != nil {
		return core.Page{}, true, err
	}
	if !active.IsOwner || active.MaxContentRating != "" || !l.app.catalog.AllowsLocalTitleRanks(ctx, q.Filter, active.ID) {
		return core.Page{}, false, nil
	}
	if l.app.safety != nil {
		genres, keywords := l.app.safety.BrowseBlocks(active)
		if len(genres) > 0 || len(keywords) > 0 ||
			!reflect.DeepEqual(l.app.safety.BrowseShareFilter(active, core.TypeMovie), core.Filter{}) ||
			!reflect.DeepEqual(l.app.safety.BrowseShareFilter(active, core.TypeShow), core.Filter{}) {
			return core.Page{}, false, nil
		}
	}
	if l.app.state == nil {
		return core.Page{}, false, nil
	}
	if hidden, err := l.app.state.HasHiddenRecordingCopies(ctx, active.ID); err != nil || hidden {
		return core.Page{}, false, nil
	}
	if stepAside := l.app.newStepAsideFor(l.protocol); stepAside != nil && stepAside.Active() {
		return core.Page{}, false, nil
	}
	svc := l.app.localMediaService()
	if svc == nil {
		return core.Page{}, false, nil
	}
	movies, shows := len(q.Types) == 0, len(q.Types) == 0
	for _, typ := range q.Types {
		switch typ {
		case core.TypeMovie:
			movies = true
		case core.TypeShow:
			shows = true
		default:
			return core.Page{}, false, nil
		}
	}
	if len(q.Types) == 0 && len(q.UnservedTypes) > 0 {
		movies, shows = false, false
		for _, typ := range q.UnservedTypes {
			switch strings.ToLower(typ) {
			case "movie":
				movies = true
			case "show", "series":
				shows = true
			case "folder", "video":
			default:
				return core.Page{}, false, nil
			}
		}
	}
	movies = movies && mediaType != core.TypeShow && !slices.Contains(q.ExcludedTypes, core.TypeMovie)
	shows = shows && mediaType != core.TypeMovie && !slices.Contains(q.ExcludedTypes, core.TypeShow)
	personalQ := q
	personalQ.Types = nil
	var folders, videos bool
	if !q.CatalogueOnly {
		folders, videos = personalQueryKinds(personalQ)
	}
	vctx := core.WithLibraryVisibilityScope(core.WithCatalogViewer(ctx, active), q.Filter)
	keys, total, err := svc.BrowseMixedTitleKeys(vctx, lib.ID, localmedia.PersonalBrowse{
		Folders: folders, Videos: videos, Desc: q.Desc, Limit: q.Limit, Offset: q.Offset,
		StartAt: q.StartAt, AdjacentTo: q.AdjacentTo, After: q.After,
	}, movies, shows)
	if errors.Is(err, localmedia.ErrNotFound) {
		return core.Page{}, true, core.ErrNotFound
	}
	if err != nil {
		return core.Page{}, true, err
	}
	var catalogueKeys []core.RatingKey
	for _, key := range keys {
		if !key.IsLocalPersonalKey() {
			catalogueKeys = append(catalogueKeys, key)
		}
	}
	titles, err := l.app.catalog.CachedAdmittedLocalTitles(vctx, catalogueKeys)
	if err != nil {
		return core.Page{}, true, err
	}
	items := make([]core.Title, 0, len(keys))
	view := surfaceViewerPolicy{app: l.app}
	for _, key := range keys {
		title, ok := titles[key]
		if key.IsLocalPersonalKey() {
			if personal, err := l.app.personalStoredTitle(vctx, key); err == nil && personal != nil {
				title, ok = *personal, true
			}
		}
		if !ok || !frontend.TitleAllowedContext(vctx, view, active, &title) {
			// A concurrent metadata or policy change can invalidate the
			// stored projection. The ordinary source path rechecks it.
			return core.Page{}, false, nil
		}
		items = append(items, title)
	}
	if q.CatalogueOnly {
		frontend.RememberRankedLibraryCards(ctx, active.ID, items)
	}
	return core.Page{Items: items, Total: total, TotalExact: true}, true, nil
}

// admittedLocalMovies applies the same catalogue and library rules as browse
// in SQL, then checks share restrictions using prepared safety facts.
func (a *App) admittedLocalMovies(ctx context.Context, viewer *core.User, f core.Filter, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	titles, err := a.catalog.LocalLibraryTitles(ctx, f, keys)
	if err != nil || len(titles) == 0 {
		return titles, err
	}
	ctx = a.safety.PrepareTitlePolicy(ctx, viewer, slices.Collect(maps.Values(titles)))
	for key, title := range titles {
		if !a.safety.PolicyAllowedContext(ctx, viewer, &title) {
			delete(titles, key)
		}
	}
	return titles, nil
}

func titleProtocol(ctx context.Context) core.Protocol {
	if protocol := core.LiveApp(ctx); protocol != "" {
		return core.Protocol(protocol)
	}
	for surface := range libraryPresentations {
		if _, mounted := frontend.MountPrefix(ctx, surface); mounted {
			return surface
		}
	}
	return ""
}

// viewerLocalMovies uses the same library admission as detail. A background
// caller without a surface can accept a title through any surface's own policy.
func (a *App) viewerLocalMovies(ctx context.Context, viewer *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	if a.catalog == nil || a.safety == nil || viewer == nil || !slices.ContainsFunc(keys, func(key core.RatingKey) bool {
		return key.Kind() == core.KindMovie
	}) {
		return nil, nil
	}
	if protocol := titleProtocol(ctx); protocol != "" {
		// A request reads admission through its own record, so its point
		// lookups reuse what its lists already read.
		return frontend.ReadLocalMovieAdmission(ctx, viewer, keys, func(ctx context.Context, viewer *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			return a.readViewerLocalMovies(ctx, protocol, viewer, keys)
		})
	}
	out := make(map[core.RatingKey]core.Title)
	for protocol := range libraryPresentations {
		titles, err := a.readViewerLocalMovies(ctx, protocol, viewer, keys)
		if err != nil {
			return nil, err
		}
		maps.Copy(out, titles)
	}
	return out, nil
}

func (a *App) readViewerLocalMovies(ctx context.Context, protocol core.Protocol, viewer *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	read, _ := reqmemo.Do(ctx, "app:localmovies:"+string(protocol), func() (func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]core.Title, error), error) {
		return experience.BindLocalMovieTitles(a.experienceLibraryDeps(protocol)), nil
	})
	return read(ctx, viewer, keys)
}

// cachedViewerTitle resolves the local admission before the catalogue's
// general release policy. The fallback retains the caller's catalogue checks.
func (a *App) cachedViewerTitle(ctx context.Context, viewer *core.User, key core.RatingKey) (*core.Title, error) {
	local, err := a.viewerLocalMovies(ctx, viewer, []core.RatingKey{key})
	if err != nil {
		return nil, err
	}
	if title, ok := local[key]; ok {
		return &title, nil
	}
	return a.catalog.CachedGet(ctx, key)
}

func (a *App) cachedViewerTitles(ctx context.Context, viewer *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	local, err := a.viewerLocalMovies(ctx, viewer, keys)
	if err != nil {
		return nil, err
	}
	if len(local) == 0 {
		return a.catalog.CachedGetMany(ctx, keys)
	}
	var other []core.RatingKey
	for _, key := range keys {
		if _, ok := local[key]; !ok {
			other = append(other, key)
		}
	}
	if len(other) == 0 {
		return local, nil
	}
	titles, err := a.catalog.CachedGetMany(ctx, other)
	if err != nil {
		return nil, err
	}
	for key, title := range titles {
		local[key] = title
	}
	return local, nil
}

// plexCatalogue keeps the base catalogue's optional interfaces when the
// availability wrapper is absent.
type plexCatalogue struct {
	*catalog.Catalog
	app *App
}

func (c *plexCatalogue) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	return c.app.plexCatalogueTitle(ctx, key)
}

// plexCatalogueTitle is the direct title lookup behind Plex's catalogue port.
// Check file membership under the authenticated viewer before trying the
// general catalogue, which may refresh provider metadata.
func (a *App) plexCatalogueTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if key.Kind() == core.KindMovie {
		viewer, err := a.cachedTitleViewer(ctx)
		if err != nil {
			return nil, err
		}
		titles, err := a.viewerLocalMovies(core.WithLiveApp(ctx, "plex"), viewer, []core.RatingKey{key})
		if err != nil {
			return nil, err
		}
		if title, ok := titles[key]; ok {
			return &title, nil
		}
	}
	return a.catalog.Get(ctx, key)
}
