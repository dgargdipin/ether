package app

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

// A policy write is the upgrade path too. Until this generation exists the
// request uses the live SQL predicate to preserve complete, authorized rows.
func (a *App) publishViewerPluginShelfAdmission(ctx context.Context, viewerID int64) {
	if a.pluginsRT == nil || a.catalog == nil || a.safety == nil || a.users == nil {
		return
	}
	viewer, err := a.users.PolicyUser(ctx, viewerID)
	if err != nil || viewer == nil {
		if errors.Is(err, core.ErrNotFound) {
			a.removeViewerPluginShelfAdmission(ctx, viewerID)
		}
		return
	}
	err = a.refreshViewerPluginShelfAdmission(ctx, viewer)
	if err != nil {
		a.log.Warn("publish plugin shelf policy", "viewer", viewerID, "err", err)
	}
}

func (a *App) refreshViewerPluginShelfAdmission(ctx context.Context, viewer *core.User) error {
	adapter := a.pluginsRT.kindCatalog
	libs, err := adapter.Libraries(ctx)
	if err != nil {
		return err
	}
	policy := a.pluginShelfViewerPolicy(viewer)
	var allowed []core.LibraryID
	for _, lib := range libs {
		if lib.IsPluginBacked() && viewer.AllowsLibrary(lib.ID) && adapter.IsPluginLibraryActive(ctx, lib) {
			if err := adapter.PublishViewerShelfAdmission(ctx, lib, viewer.ID, policy); err != nil {
				if errors.Is(err, core.ErrNotFound) {
					continue
				}
				return err
			}
			allowed = append(allowed, lib.ID)
		}
	}
	return a.pluginsRT.pluginitems.PruneViewerShelfLibraries(ctx, viewer.ID, allowed)
}

func (a *App) republishPluginShelfPolicies(ctx context.Context) {
	if a.pluginsRT == nil || a.users == nil {
		return
	}
	viewers, err := a.users.Users(ctx)
	if err != nil {
		a.log.Warn("read viewers for plugin shelf publication", "err", err)
		return
	}
	for _, viewer := range viewers {
		a.publishViewerPluginShelfAdmission(ctx, viewer.ID)
	}
}

func (a *App) pluginShelfViewerPolicy(viewer *core.User) libraryfilter.PluginTitlePolicy {
	policy := (surfaceViewerPolicy{app: a}).PluginTitleCataloguePolicy(viewer)
	policy.RatingCap = viewer.MaxContentRating
	policy.BlockedGenres, _ = a.safety.BrowseBlocks(viewer)
	policy.Movie = a.safety.BrowseShareFilter(viewer, core.TypeMovie)
	policy.Show = a.safety.BrowseShareFilter(viewer, core.TypeShow)
	return policy
}

// An existing catalogue's next completed sync is its upgrade/restore publish
// point. A newly installed kind also takes this path on its first sync.
func (a *App) publishPluginShelfAdmissionOnSync(ctx context.Context, id core.LibraryID) {
	if a.pluginsRT == nil || a.catalog == nil || a.users == nil || a.safety == nil || a.libraries == nil {
		return
	}
	lib, err := a.libraries.Get(ctx, id)
	if err != nil || !lib.IsPluginBacked() {
		return
	}
	a.publishPluginShelfAdmissionForLibrary(ctx, a.pluginsRT.kindCatalog, lib)
}

// The kind registration writer also publishes for push-only plugins.
func (a *App) publishPluginShelfAdmissionForLibrary(ctx context.Context, adapter *adapters.KindCatalog, lib core.Library) {
	if a.catalog == nil || a.users == nil || a.safety == nil || !adapter.IsPluginLibraryActive(ctx, lib) {
		return
	}
	views := []core.Library{lib}
	if lib.Source == core.LibraryPlugin {
		libraries, err := adapter.Libraries(ctx)
		if err != nil {
			a.log.Warn("read collection shelf views", "library", lib.ID, "err", err)
			return
		}
		for _, view := range libraries {
			if view.Source == core.LibraryCollection && view.PluginID == lib.PluginID && view.KindKey == lib.KindKey &&
				adapter.IsPluginLibraryActive(ctx, view) {
				views = append(views, view)
			}
		}
	}
	viewers, err := a.users.Users(ctx)
	if err != nil {
		return
	}
	publish := func(viewer *core.User) bool {
		policy := a.pluginShelfViewerPolicy(viewer)
		for _, view := range views {
			if viewer.AllowsLibrary(view.ID) {
				if err := adapter.PublishViewerShelfAdmission(ctx, view, viewer.ID, policy); err != nil {
					a.log.Warn("publish plugin shelf policy", "library", view.ID, "viewer", viewer.ID, "err", err)
					return false
				}
			}
		}
		return true
	}
	// The owner reference is published last so it can act as a durable
	// receipt that an older push-only catalogue has been initialized.
	var owner *core.User
	for _, entry := range viewers {
		viewer, err := a.users.PolicyUser(ctx, entry.ID)
		if err != nil {
			a.log.Warn("read plugin shelf viewer", "viewer", entry.ID, "err", err)
			return
		}
		if viewer == nil {
			continue
		}
		if viewer.IsOwner {
			owner = viewer
			continue
		}
		if !publish(viewer) {
			return
		}
	}
	if owner != nil {
		publish(owner)
	}
}

func (a *App) publishPluginShelfAdmissionOnFirstPush(ctx context.Context, id core.LibraryID) {
	if a.pluginsRT == nil || a.pluginsRT.pluginitems == nil {
		return
	}
	join, predicate := a.users.OwnerViewerJoin("u", "v.viewer_id")
	if published, err := a.pluginsRT.pluginitems.HasShelfAdmissionWhere(ctx, id, join, predicate); err != nil {
		a.log.Warn("read plugin shelf publication", "library", id, "err", err)
	} else if !published {
		a.publishPluginShelfAdmissionOnSync(ctx, id)
	}
}

// A library upgraded from before the shelf index, or restored, has nothing
// published until its next sync. Its first read publishes it instead, so
// pages read the index once online work has built it rather than reading
// every match of each shelf meanwhile.
func (a *App) publishUnpublishedPluginShelves(id core.LibraryID, done func()) bool {
	return a.background.Start(func(ctx context.Context) {
		defer done()
		a.publishPluginShelfAdmissionOnFirstPush(ctx, id)
	})
}

func (a *App) removeViewerPluginShelfAdmission(ctx context.Context, viewerID int64) {
	if a.pluginsRT != nil && a.pluginsRT.pluginitems != nil {
		if err := a.pluginsRT.pluginitems.RemoveShelfAdmissionViewer(ctx, viewerID); err != nil {
			a.log.Warn("remove plugin shelf policy", "viewer", viewerID, "err", err)
		}
	}
}
