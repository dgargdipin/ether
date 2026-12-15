package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// watchTogether lists the watch-together rooms open on the running
// frontends, as a Jellyfin Web member of that viewer would see them in
// SyncPlay. Nil before the frontends start.
func (r *frontendRuntime) watchTogether(ctx context.Context, viewer *core.Viewer) []frontend.PartyView {
	if r == nil || viewer == nil {
		return nil
	}
	parties := r.parties.Load()
	if parties == nil {
		return nil
	}
	return parties.List(ctx, frontend.PartyActor{Viewer: viewer, Protocol: "jellyfin"})
}
