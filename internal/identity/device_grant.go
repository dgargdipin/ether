package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// ResolveDevice validates the stored grant binding without extending expiry or
// changing last-used/activity data. It returns the actual current expiry.
func (g *Grants) ResolveDevice(ctx context.Context, surface, credential string, device core.Device) (*core.Viewer, time.Time, error) {
	if device.ID == "" {
		return nil, time.Time{}, core.ErrUnauthorized
	}
	viewer, _, expires, err := g.ResolveGrantDevice(ctx, surface, credential, device.ID)
	return viewer, expires, err
}

// ResolveGrantDevice returns the verified stored device binding. An omitted
// claim is allowed; a supplied claim must match. No grant or activity writes
// occur, and missing device bindings fail closed.
func (g *Grants) ResolveGrantDevice(ctx context.Context, surface, credential, claim string) (*core.Viewer, core.Device, time.Time, error) {
	hash, ok := grantHash(credential)
	if !ok || surface == "" || surface == SurfaceOwnerAPI {
		return nil, core.Device{}, time.Time{}, core.ErrUnauthorized
	}
	queued := g.queuedExpiry(hash, surface)
	row, err := g.readGrant(ctx, surface, hash)
	if err != nil {
		return nil, core.Device{}, time.Time{}, err
	}
	device := row.device
	if device.ID == "" || (claim != "" && claim != device.ID) {
		return nil, core.Device{}, time.Time{}, core.ErrUnauthorized
	}
	expires := row.expires
	// A queued sliding refresh already extends the grant (#648); report
	// and judge the effective expiry, not the not-yet-written row.
	if queued > expires {
		expires = queued
	}
	if row.profileDeadline > 0 {
		expires = min(expires, row.profileDeadline)
	}
	if expires <= g.now().UnixMilli() {
		return nil, core.Device{}, time.Time{}, core.ErrUnauthorized
	}
	viewer, err := g.viewers.ActiveUser(ctx, row.viewerID)
	if err != nil {
		return nil, core.Device{}, time.Time{}, err
	}
	if viewer == nil || viewer.ID != row.viewerID {
		return nil, core.Device{}, time.Time{}, core.ErrUnauthorized
	}
	copyViewer := *viewer
	copyViewer.IsOwner = row.owner == 1
	return &copyViewer, device, time.UnixMilli(expires).UTC(), nil
}

// grantRead holds the durable fields common to grant and device validation.
// Each caller still applies its own scope, device, expiry and activity rules.
type grantRead struct {
	hash, scopes                                 string
	viewerID, lastUsed, expires, profileDeadline int64
	owner                                        int
	device                                       core.Device
}

func (g *Grants) readGrant(ctx context.Context, surface, hash string) (grantRead, error) {
	key := fmt.Sprintf("identity:grant:%p:%d:%s:%s", g, g.Generation(), surface, hash)
	return reqmemo.Do(ctx, key, func() (grantRead, error) {
		var r grantRead
		deadline := "0"
		if surface == "vela" {
			deadline = `COALESCE((SELECT MIN(s.absolute_expiry)
				FROM identity_refresh_families f JOIN vela_profile_sessions s ON s.family_id=f.id
				WHERE f.access_hash=g.hash),0)`
		}
		err := store.ScanRead(ctx, g.authenticationReader(), `SELECT g.hash,g.viewer_id,u.is_owner,g.last_used,g.expires,g.scopes,
			g.device_id,g.client,g.product,g.version,`+deadline+`
			FROM identity_grants g JOIN auth_users u ON u.id=g.viewer_id
			WHERE g.hash=? AND g.surface=? AND g.revoked=0 AND u.active=1
			AND (u.origin<>'dlna_guest' OR g.surface='dlna')`, []any{hash, surface},
			&r.hash, &r.viewerID, &r.owner, &r.lastUsed, &r.expires, &r.scopes,
			&r.device.ID, &r.device.Client, &r.device.Product, &r.device.Version, &r.profileDeadline)
		if errors.Is(err, sql.ErrNoRows) {
			err = core.ErrUnauthorized
		}
		return r, err
	})
}
