package app

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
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
	if plain.ExtraFallback == "show" {
		plain.ExtraFallback = ""
	}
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
	if !active.IsOwner || active.MaxContentRating != "" || !l.app.catalog.AllowsLocalTitleRanks(q.Filter, active.ID) {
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
