package vela

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// File URLs can be opened by readers and download managers that cannot send
// Vela headers. The ticket carries the issuing grant and device binding.
type ticketAccess struct {
	viewerID int64
	scope    string
	device   frontend.Device
	key      frontend.RatingKey
}

func (a ticketAccess) currentViewer(ctx context.Context, identity frontend.SurfaceIdentity) (*frontend.Viewer, error) {
	grants, ok := identity.(frontend.GrantScopes)
	if !ok || a.scope == "" || a.device.ID == "" {
		return nil, frontend.ErrUnauthorized
	}
	viewer, err := grants.GrantScopeCurrent(ctx, a.scope, a.device)
	if err != nil {
		return nil, err
	}
	if viewer == nil || viewer.ID != a.viewerID {
		return nil, frontend.ErrUnauthorized
	}
	return viewer, nil
}

func (a ticketAccess) itemRequest(viewer *frontend.Viewer) frontend.ItemRequest {
	return frontend.ItemRequest{Viewer: viewer, Device: a.device, Key: a.key}
}
