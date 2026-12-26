package app

import (
	"context"
	"path/filepath"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/webclient"
)

// watchTogether lists the watch-together rooms open on the running
// frontends, as a Jellyfin Web member of that viewer would see them in
// SyncPlay. Nil means the browser feature is unavailable.
func (r *frontendRuntime) watchTogether(ctx context.Context, viewer *core.Viewer) []frontend.PartyView {
	if r == nil || viewer == nil {
		return nil
	}
	parties := r.parties.Load()
	if parties == nil {
		return nil
	}
	clients := r.app.clientsDirInfo()
	// A writable clients directory can install Jellyfin Web on the first visit.
	if clients.Dir == "" || (clients.ReadOnly && !webclient.Ready(filepath.Join(clients.Dir, "jellyfin-web"))) {
		return nil
	}
	return parties.List(ctx, frontend.PartyActor{Viewer: viewer, Protocol: "jellyfin"})
}
