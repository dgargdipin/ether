package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

// favoriteAllowed binds current catalogue, collection, and channel dependencies.
func (a *App) favoriteAllowed(ctx context.Context, u *core.User, subject favorites.Subject, visibility experience.Visibility) bool {
	if subject.Kind != favorites.KindTitle {
		return a.favoriteNonTitleAllowed(ctx, u, subject, visibility)
	}
	key, err := core.ParseRatingKey(subject.ID)
	return err == nil && a.viewerTitleAllowed(ctx, u, key, visibility, false)
}

func (a *App) favoriteNonTitleAllowed(ctx context.Context, u *core.User, subject favorites.Subject, visibility experience.Visibility) bool {
	var sources experience.FavoriteSources
	if a.catalog != nil {
		sources.PersonPage = a.favoritePersonPage
	}
	if a.collections != nil {
		sources.Collection = a.collections.Get
	}
	if a.livetv != nil && subject.Kind == favorites.KindChannel {
		sources.ChannelAllowed = func(ctx context.Context, viewer *core.User, id string) (bool, error) {
			return a.livetv.ChannelPermitted(ctx, viewer, id)
		}
	}
	if subject.Kind == favorites.KindEntity {
		sources.EntityAllowed = a.favoriteEntityAllowed
	}
	return experience.FavoriteAllowed(ctx, u, experience.FavoriteSubject{Kind: experience.FavoriteKind(subject.Kind), ID: subject.ID}, visibility, sources)
}

// favoriteAllowedStored is the row-receipt admission check. It reads the
// catalogue mirror and does not refresh a season or show from a provider,
// so issuing home receipts cannot wait on the network.
func (a *App) favoriteAllowedStored(ctx context.Context, u *core.User, subject favorites.Subject, visibility experience.Visibility) bool {
	if subject.Kind != favorites.KindTitle {
		if a.catalog != nil {
			visibility.GetTitle = a.catalog.CachedGet
		}
		return a.favoriteNonTitleAllowed(ctx, u, subject, visibility)
	}
	key, err := core.ParseRatingKey(subject.ID)
	if err != nil {
		return false
	}
	return a.viewerTitleAllowed(ctx, u, key, visibility, true)
}

// favoriteStoredTitleKeys is favoriteAllowedStored for a batch of
// catalogue titles: one cached read of the titles and their parents and one
// read of their policy evidence, instead of each per title. It decides
// catalogue keys only; plugin and personal keys, and every key when a read
// fails, are left to the check of one subject.
func (a *App) favoriteStoredTitleKeys(ctx context.Context, u *core.User, keys []core.RatingKey, visibility experience.Visibility) map[core.RatingKey]bool {
	if u == nil || a.catalog == nil {
		return nil
	}
	catalogue := make([]core.RatingKey, 0, len(keys))
	for _, key := range keys {
		if !key.IsPluginKey() && !a.isPersonalLocalKey(key) {
			catalogue = append(catalogue, key)
		}
	}
	if len(catalogue) == 0 {
		return nil
	}
	allowed, err := a.viewerTitleKeysCached(ctx, u, catalogue, visibility)
	if err != nil {
		return nil
	}
	decided := make(map[core.RatingKey]bool, len(catalogue))
	for _, key := range catalogue {
		decided[key] = allowed[key]
	}
	return decided
}

func (a *App) favoriteEntityAllowed(ctx context.Context, viewer *core.User, rawKey string) (bool, error) {
	if a == nil || viewer == nil || a.pluginsRT == nil {
		return false, nil
	}
	if a.pluginsRT.mgr == nil {
		return false, nil
	}
	key, ok := favorites.ParseEntityKey(rawKey)
	if !ok {
		return false, nil
	}
	return a.screenPluginViewerAllowed(ctx, a.pluginsRT.mgr, viewer, key.PluginID), nil
}

func (a *App) favoritePersonPage(ctx context.Context, person int64, offset, limit int) ([]core.Title, error) {
	page, err := a.catalog.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Person: person}, Offset: offset, Limit: limit})
	if err != nil {
		return nil, err
	}
	return page.Items, nil
}

// favoriteListTitleKeys uses the same title reads as the individual check,
// including releases or metadata that Get may refresh.
func (a *App) favoriteListTitleKeys(ctx context.Context, u *core.User, keys []core.RatingKey, visibility experience.Visibility) map[core.RatingKey]bool {
	ctx = core.WithCatalogViewer(ctx, u)
	allowed := make(map[core.RatingKey]bool, len(keys))
	var catalogue []core.RatingKey
	for _, key := range keys {
		switch {
		case key.IsPluginKey():
			allowed[key] = a.pluginFavoriteAllowed(ctx, u, key)
		case a.isPersonalLocalKey(key):
			allowed[key] = a.localPersonalFavoriteAllowed(ctx, u, key)
		default:
			catalogue = append(catalogue, key)
		}
	}
	if a.catalog == nil || len(catalogue) == 0 {
		return allowed
	}
	local, err := a.viewerLocalMovies(ctx, u, catalogue)
	if err != nil {
		return allowed
	}
	for key := range local {
		allowed[key] = true
	}
	a.catalog.PreloadStored(ctx, catalogue)
	titles := make([]core.Title, 0, len(catalogue))
	for _, key := range catalogue {
		if allowed[key] {
			continue
		}
		if title, err := a.catalog.Get(ctx, key); err == nil && title != nil && title.Key == key {
			titles = append(titles, *title)
		}
	}
	for key := range experience.FavoriteVisibleTitleKeys(ctx, u, titles, visibility) {
		allowed[key] = true
	}
	return allowed
}

// favoriteTitlesCached rechecks current policy through the local catalogue
// cache only. It never binds Get or Browse, so this path cannot refresh metadata.
func (a *App) favoriteTitlesCached(ctx context.Context, u *core.User, keys []core.RatingKey, visibility experience.Visibility) (bool, error) {
	if u == nil {
		return false, nil
	}
	catalogue := make([]core.RatingKey, 0, len(keys))
	for _, key := range keys {
		if a.isPersonalLocalKey(key) {
			if !a.localPersonalFavoriteAllowed(ctx, u, key) {
				return false, nil
			}
			continue
		}
		if !key.IsPluginKey() {
			catalogue = append(catalogue, key)
		} else if !a.pluginFavoriteAllowed(ctx, u, key) {
			return false, nil
		}
	}
	if len(catalogue) == 0 && len(keys) > 0 {
		return true, nil
	}
	if a.catalog == nil {
		return false, nil
	}
	allowed, err := a.viewerTitleKeysCached(ctx, u, catalogue, visibility)
	if err != nil {
		return false, err
	}
	for _, key := range catalogue {
		if !allowed[key] {
			return false, nil
		}
	}
	return true, nil
}

// pluginFavoriteAllowed admits a plugin library's item the viewer may see. It
// reads the stored plugin catalogue only, so it never waits on the plugin.
func (a *App) pluginFavoriteAllowed(ctx context.Context, u *core.User, key core.RatingKey) bool {
	_, _, err := a.sharedPluginArtworkItem(ctx, u, core.Device{}, key)
	return err == nil
}

// Read the receipt candidates together under the current policy fence. The
// receipt issuer has already loaded the active viewer for this pass.
func (a *App) pluginReceiptTitlesAllowed(ctx context.Context, viewer *core.User, keys []core.RatingKey) map[core.RatingKey]bool {
	if a.pluginsRT == nil || a.pluginsRT.kindCatalog == nil {
		return nil
	}
	catalog := a.pluginsRT.kindCatalog
	ctx = reqmemo.With(core.WithCatalogViewer(ctx, viewer))
	items, err := catalog.ItemsMany(ctx, keys)
	if err != nil {
		return nil
	}
	grants := a.pluginLibraryGrants(ctx, catalog, viewer, items)
	allowed := make(map[core.RatingKey]bool, len(items))
	for key, item := range items {
		allowed[key] = item.Title.Key == key && grants[key] && experience.TitleAllowedContext(ctx, a.safety, viewer, &item.Title)
	}
	return allowed
}

func (a *App) localPersonalFavoriteAllowed(ctx context.Context, u *core.User, key core.RatingKey) bool {
	_, err := a.sharedPersonalArtworkItem(ctx, u, core.Device{}, key)
	return err == nil
}

// favoriteTitleRole names what a liked title is, for role lists (Liked Songs,
// followed artists): a plugin item's level role from the stored plugin
// catalogue, a catalogue title's type from its key. Never a provider call.
func (a *App) favoriteTitleRole(ctx context.Context, key core.RatingKey) string {
	if !key.IsPluginKey() {
		switch key.Kind() {
		case core.KindMovie:
			return string(core.TypeMovie)
		case core.KindShow:
			return string(core.TypeShow)
		case core.KindSeason:
			return string(core.TypeSeason)
		case core.KindEpisode:
			return string(core.TypeEpisode)
		case core.KindLocal:
			if key.IsLocalFolderKey() {
				return "folder"
			}
			if a.isPersonalLocalKey(key) {
				return "video"
			}
			return string(core.TypeMovie)
		}
		return ""
	}
	if a == nil || a.pluginsRT == nil || a.pluginsRT.kindCatalog == nil {
		return ""
	}
	views, err := a.pluginsRT.kindCatalog.ItemsMany(ctx, []core.RatingKey{key})
	piv, ok := views[key]
	if err != nil || !ok {
		return ""
	}
	if piv.Title.MediaRole != "" {
		return string(piv.Title.MediaRole)
	}
	return string(piv.Title.Type)
}
