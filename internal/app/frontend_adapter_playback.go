package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/frontendadapter"
)

func adapterTicketCaps(adapter, client, deviceName string) core.ClientCaps {
	return core.ClientCaps{
		Protocol: core.Protocol("plugin:" + adapter), ClientID: client, Product: adapter,
		DeviceName: deviceName, NoPlaybackTelemetry: true,
	}
}

func (a *App) trackRawAdapterTicket(ctx context.Context, viewer *core.Viewer, grant frontendadapter.StreamGrant, token string, accept []string, media *frontend.KindMedia) func() *frontendadapter.RawTicketDelivery {
	if a.playback == nil {
		return nil
	}
	ref, err := core.ParseItemRef(grant.ItemID)
	if err != nil || ref.Plugin() != grant.Adapter {
		return nil
	}
	item, _, err := a.pluginsRT.pluginitems.GetByRef(ctx, ref)
	if err != nil {
		return nil
	}
	part := -1
	if grant.PartIndex != nil {
		part = *grant.PartIndex
	}
	prefix := frontendadapter.TicketPlaybackClientPrefix(token)
	scope := fmt.Sprintf("%d/%s", part, strings.Join(accept, ","))
	client := fmt.Sprintf("%sraw/%x", prefix, sha256.Sum256([]byte(scope)))
	duration := media.Duration
	if duration <= 0 && media.StoredMedia != nil && !media.StoredMedia.Estimated {
		duration = media.StoredMedia.Duration
	}
	title := &core.Title{Key: item.Key, Title: item.Title}
	caps := adapterTicketCaps(grant.Adapter, client, grant.DeviceName)
	return func() *frontendadapter.RawTicketDelivery {
		write, done := a.playback.TrackRawAdapterDelivery(viewer, title, caps, duration)
		if write == nil {
			return nil
		}
		return &frontendadapter.RawTicketDelivery{
			Bytes: write, Close: done,
			Live: func() bool { return a.playback.HasLiveSessionWithClientPrefix(prefix) },
		}
	}
}

func (a *App) reportAdapterPlayback(ctx context.Context, pluginID string, viewerID int64, report plugins.FrontendPlaybackReport) error {
	if a.playback == nil || a.state == nil || a.pluginsRT == nil || a.pluginsRT.adapterTickets == nil {
		return plugins.ErrUnavailable
	}
	u, err := url.Parse(report.StreamURL)
	if err != nil {
		return plugins.ErrNotFound
	}
	_, token, ok := strings.Cut(u.Path, frontendadapter.AdapterMediaPath)
	if !ok {
		_, token, ok = strings.Cut(u.Path, frontendadapter.KindMediaPath)
	}
	adapterKey, active := plugins.AdapterKeyFromContext(ctx)
	if !ok || !active || strings.Contains(token, "/") {
		return plugins.ErrNotFound
	}
	grant, err := a.pluginsRT.adapterTickets.Redeem(token)
	if err != nil || grant.ViewerID != viewerID || grant.Adapter != pluginID || grant.AdapterKey != adapterKey {
		return plugins.ErrNotFound
	}
	ref, item, _, err := a.adapterItemAccess(ctx, pluginID, viewerID, report.ItemRef, grant.PartIndex)
	if errors.Is(err, core.ErrNotFound) {
		return plugins.ErrNotFound
	}
	if err != nil {
		return err
	}
	if ref.String() != grant.ItemID {
		return plugins.ErrNotFound
	}
	pos := time.Duration(*report.PositionMS) * time.Millisecond
	duration := time.Duration(report.DurationMS) * time.Millisecond
	ps, err := a.playback.ReportAdapterTicketProgress(viewerID, item.Key, core.Protocol("plugin:"+pluginID), frontendadapter.TicketPlaybackClientPrefix(token), pos, duration, report.State, report.DeviceName)
	if errors.Is(err, core.ErrNotFound) {
		return plugins.ErrNotFound
	}
	if err != nil {
		return err
	}
	return a.state.Progress(frontend.WithTimelineStatus(ctx, report.State), viewerID, item.Key, pos, ps.Info.Duration, report.State)
}
