package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/frontendadapter"
)

func (a *App) adapterArtURL(issuer *frontendadapter.TicketIssuer) func(context.Context, string, int64, string, plugins.ArtURLOptions) (string, error) {
	return func(ctx context.Context, pluginID string, viewerID int64, itemRef string, opts plugins.ArtURLOptions) (string, error) {
		key, ok := plugins.AdapterKeyFromContext(ctx)
		if !ok || issuer == nil || a.pluginsRT == nil || a.pluginsRT.adapterCtrl == nil {
			return "", plugins.ErrPermissionDenied
		}
		mount := a.pluginsRT.adapterCtrl.MountPath(frontendadapter.AdapterID(pluginID, key))
		var grant frontendadapter.ArtworkGrant
		var err error
		if opts.BlobRef != "" {
			grant, err = a.adapterDirectoryArtwork(ctx, pluginID, key, mount, viewerID, opts.BlobRef)
		} else {
			grant, err = a.adapterArtwork(ctx, pluginID, key, mount, viewerID, itemRef, opts.Role)
		}
		if err != nil {
			return "", err
		}
		token, err := issuer.IssueArtwork(grant)
		if err != nil {
			return "", plugins.ErrUnavailable
		}
		path := (&url.URL{Path: mount + frontendadapter.AdapterArtworkPath + token}).EscapedPath()
		if opts.Absolute {
			if origin := a.adapterStreamOrigin(ctx, pluginID); origin != "" {
				path = strings.TrimRight(origin, "/") + path
			}
		}
		return path, nil
	}
}

// artworkAdapter rechecks the enabled adapter and the exact mount of the grant.
func (a *App) artworkAdapter(ctx context.Context, pluginID, key, mount string) (plugins.FrontendAdapterMeta, bool) {
	if mount == "" || a.pluginsRT == nil || a.pluginsRT.mgr == nil || a.cfg == nil ||
		!a.cfg.Read().Frontends[string(frontendadapter.AdapterID(pluginID, key))].Enabled {
		return plugins.FrontendAdapterMeta{}, false
	}
	rec, err := a.pluginsRT.mgr.Get(ctx, pluginID)
	if err != nil || !rec.Enabled || !rec.Manifest.HasCapability(plugins.CapFrontendAdapter) {
		return plugins.FrontendAdapterMeta{}, false
	}
	for _, meta := range enabledAdapterMetas(rec) {
		if meta.Key == key && meta.PathPrefix == mount {
			return meta, true
		}
	}
	return plugins.FrontendAdapterMeta{}, false
}

// adapterArtwork uses the same library grants, Rules and content policy as
// viewer-scoped adapter reads. The locator comes from the stored item.
func (a *App) adapterArtwork(ctx context.Context, pluginID, key, mount string, viewerID int64, itemRef, role string) (frontendadapter.ArtworkGrant, error) {
	noArt := frontendadapter.ArtworkGrant{}
	ref, err := core.ParseItemRef(itemRef)
	if err != nil || ref.Plugin() != pluginID {
		return noArt, core.ErrNotFound
	}
	meta, ok := a.artworkAdapter(ctx, pluginID, key, mount)
	if !ok || !slices.Contains(meta.Libraries, ref.Kind()) {
		return noArt, core.ErrNotFound
	}
	ctx = plugins.WithCallContext(ctx, "/ether/v1/frontend/"+key+"/", "")
	viewer, lib, allowed, err := a.adapterKindLibrary(ctx, pluginID, viewerID, ref.Kind())
	if err != nil || !allowed {
		return noArt, core.ErrNotFound
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	ids, err := a.adapterKindVisibleIDs(ctx, pluginID, ref.Kind(), viewer, lib, []string{ref.External()})
	if err != nil || len(ids) != 1 {
		return noArt, core.ErrNotFound
	}
	item, id, err := a.pluginsRT.pluginitems.GetByRef(ctx, ref)
	if err != nil || id != lib.ID {
		return noArt, core.ErrNotFound
	}
	for _, art := range item.Art {
		if strings.TrimSpace(art.Source()) != "" && (role == "" || role == art.Role) {
			return frontendadapter.ArtworkGrant{
				ViewerID: viewerID, LibraryID: id, PluginID: pluginID, AdapterKey: key,
				Mount: mount, ItemRef: ref, Artwork: art,
			}, nil
		}
	}
	return noArt, core.ErrNotFound
}

func (a *App) directoryArtworkLibraries(ctx context.Context, meta plugins.FrontendAdapterMeta, pluginID string, viewerID int64) ([]core.LibraryID, error) {
	if a.users == nil {
		return nil, core.ErrNotFound
	}
	viewer, err := a.users.PolicyUser(ctx, viewerID)
	if err != nil || viewer == nil {
		return nil, core.ErrNotFound
	}
	declared := (adapterCatalog{app: a}).resolveLibraries(ctx, pluginID, meta.Libraries)
	allowed := frontendadapter.VisibleLibraries(ctx, viewer, frontendadapter.AdapterID(pluginID, meta.Key), declared,
		(adapterManager{app: a}).AdapterLibraryVisible)
	if len(meta.Libraries) > 0 && len(allowed) == 0 {
		return nil, core.ErrNotFound
	}
	return allowed, nil
}

// Directory images have no library item. An ordinary cache blob must be in
// an adapter library that the viewer can access; a durable blob is plugin-owned.
func (a *App) adapterDirectoryArtwork(ctx context.Context, pluginID, key, mount string, viewerID int64, ref string) (frontendadapter.ArtworkGrant, error) {
	noArt := frontendadapter.ArtworkGrant{}
	meta, ok := a.artworkAdapter(ctx, pluginID, key, mount)
	if !ok {
		return noArt, core.ErrNotFound
	}
	ctx = plugins.WithCallContext(ctx, "/ether/v1/frontend/"+key+"/", "")
	visible, err := a.directoryArtworkLibraries(ctx, meta, pluginID, viewerID)
	if err != nil {
		return noArt, core.ErrNotFound
	}
	grant := frontendadapter.ArtworkGrant{ViewerID: viewerID, PluginID: pluginID, AdapterKey: key, Mount: mount}
	if strings.HasPrefix(ref, blobcache.DurableRefPrefix) {
		revision, err := blobcache.ParseDurableRef(blobcache.Ref(ref))
		if err != nil {
			return noArt, core.ErrNotFound
		}
		source, err := a.pluginsRT.mgr.HostFor(pluginID).CacheOpen(ctx, ref)
		if err != nil {
			return noArt, core.ErrNotFound
		}
		defer source.Close()
		grant.Artwork = core.KindArtRef{BlobRef: ref, Revision: revision}
		return grant, nil
	}
	revision, err := blobcache.ParseRef(ref)
	if err != nil || a.pluginsRT.blobcache == nil {
		return noArt, core.ErrNotFound
	}
	for _, kind := range meta.Libraries {
		_, lib, allowed, err := a.adapterKindLibrary(ctx, pluginID, viewerID, kind)
		if err != nil || !allowed || !slices.Contains(visible, lib.ID) {
			continue
		}
		source, err := a.pluginsRT.blobcache.Namespace(lib.Key, blobcache.Quota{}).Open(blobcache.Ref(ref))
		if err == nil {
			_ = source.Close()
			grant.LibraryID, grant.BlobKind = lib.ID, kind
			grant.Artwork = core.KindArtRef{BlobRef: ref, Revision: revision}
			return grant, nil
		}
	}
	return noArt, core.ErrNotFound
}

func (a *App) readAdapterDirectoryArtwork(ctx context.Context, grant frontendadapter.ArtworkGrant) ([]byte, error) {
	meta, ok := a.artworkAdapter(ctx, grant.PluginID, grant.AdapterKey, grant.Mount)
	if !ok {
		return nil, core.ErrNotFound
	}
	ctx = plugins.WithCallContext(ctx, "/ether/v1/frontend/"+grant.AdapterKey+"/", "")
	visible, err := a.directoryArtworkLibraries(ctx, meta, grant.PluginID, grant.ViewerID)
	if err != nil {
		return nil, core.ErrNotFound
	}
	var source io.ReadSeekCloser
	if grant.BlobKind == "" {
		if !strings.HasPrefix(grant.Artwork.BlobRef, blobcache.DurableRefPrefix) {
			return nil, core.ErrNotFound
		}
		source, err = a.pluginsRT.mgr.HostFor(grant.PluginID).CacheOpen(ctx, grant.Artwork.BlobRef)
	} else {
		if !slices.Contains(meta.Libraries, grant.BlobKind) || !slices.Contains(visible, grant.LibraryID) || a.pluginsRT.blobcache == nil {
			return nil, core.ErrNotFound
		}
		_, lib, allowed, libraryErr := a.adapterKindLibrary(ctx, grant.PluginID, grant.ViewerID, grant.BlobKind)
		if libraryErr != nil || !allowed || lib.ID != grant.LibraryID {
			return nil, core.ErrNotFound
		}
		source, err = a.pluginsRT.blobcache.Namespace(lib.Key, blobcache.Quota{}).Open(blobcache.Ref(grant.Artwork.BlobRef))
	}
	if err != nil {
		return nil, core.ErrNotFound
	}
	defer source.Close()
	data, err := io.ReadAll(io.LimitReader(source, artworkservice.MaxImageBytes+1))
	if err != nil || len(data) > artworkservice.MaxImageBytes || ctx.Err() != nil {
		return nil, core.ErrNotFound
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != grant.Artwork.Revision {
		return nil, core.ErrNotFound
	}
	return data, nil
}

func (m adapterManager) ServeAdapterArtwork(w http.ResponseWriter, r *http.Request, pluginID, key, mount string, allow func(int64) bool) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	frontendadapter.SetSandboxHeaders(w.Header())
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	a := m.app
	token, ok := strings.CutPrefix(r.URL.Path, mount+frontendadapter.AdapterArtworkPath)
	if !ok || r.URL.RawQuery != "" || a.pluginsRT == nil || a.pluginsRT.adapterTickets == nil {
		http.NotFound(w, r)
		return
	}
	grant, err := a.pluginsRT.adapterTickets.RedeemArtwork(token, pluginID, key, mount)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if allow != nil && !allow(grant.ViewerID) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "rate limited", http.StatusTooManyRequests)
		return
	}
	var data []byte
	if grant.ItemRef == "" {
		data, err = a.readAdapterDirectoryArtwork(r.Context(), grant)
	} else {
		current, currentErr := a.adapterArtwork(r.Context(), pluginID, key, mount, grant.ViewerID, grant.ItemRef.String(), grant.Artwork.Role)
		if currentErr != nil || current != grant {
			http.NotFound(w, r)
			return
		}
		data, _, err = a.readPluginArtworkURL(r.Context(), current.LibraryID, current.Artwork.ProjectedPath())
	}
	if err != nil || len(data) == 0 || len(data) > artworkservice.MaxImageBytes {
		http.NotFound(w, r)
		return
	}
	ct, err := artwork.PluginRasterType(data)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}
