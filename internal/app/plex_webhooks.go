package app

import (
	"cmp"
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontends/plex"
	"github.com/braedonsaunders/ether/internal/plextv"
)

func (a *App) wirePlexWebhooks() {
	if a.plextv == nil || a.plexWebhooks != nil {
		return
	}
	a.plexWebhooks = plextv.NewWebhookDelivery(a.plextv, a.plexWebhookSettings, a.plexWebhookPayload, a.log)
	a.closers = append(a.closers, a.plexWebhooks.Start(a.eventBus))
}

func (a *App) plexWebhookSettings() plextv.WebhookSettings {
	cfg := a.cfg.Read()
	settings := plextv.WebhookSettings{Enabled: !cfg.Plex.DisableWebhooks}
	if cfg.Frontends != nil && !cfg.Frontends["plex"].Enabled {
		settings.Enabled = false
	}
	if cfg.Plex.Claimed {
		settings.Token = cfg.Plex.Token
	}
	return settings
}

func (a *App) plexWebhookStatus() string {
	if a.plexWebhooks == nil {
		return string(plextv.WebhooksWaiting)
	}
	return string(a.plexWebhooks.Status())
}

func (a *App) plexWebhookPayload(ctx context.Context, event string, session events.PlaybackSessionContext) any {
	key, err := core.ParseRatingKey(session.TitleKey)
	if err != nil || key == 0 {
		return nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	title := &core.Title{
		Key: key, Type: core.MediaType(session.MediaType), Title: session.TitleName,
		ShowTitle: session.ShowTitle, Season: session.Season, Episode: session.Episode, Year: session.Year,
	}
	if a.catalog != nil {
		if stored, err := a.catalog.CachedTitle(lookupCtx, key); err == nil {
			title = stored
		}
	}
	viewer := core.User{ID: session.Viewer.ID, Username: session.Viewer.Username, IsOwner: session.Viewer.Role == "owner"}
	if a.users != nil {
		if found, err := a.users.ActiveUser(lookupCtx, viewer.ID); err == nil {
			viewer = *found
		}
	}
	cfg := a.cfg.Read()
	if viewer.IsOwner {
		viewer.Username = cmp.Or(cfg.Plex.OwnerUsername, viewer.Username)
	}
	return plex.PlaybackWebhookPayload(event, cmp.Or(cfg.Server.FriendlyName, "Ether"), cfg.Server.MachineIdentifier, viewer, title, plex.WebhookPlayer{
		Local: session.Network.Location == "lan", PublicAddress: session.Network.RemoteIP,
		Title: cmp.Or(session.Client.Name, session.Client.Product), UUID: session.Client.ID,
	})
}
