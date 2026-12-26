package sessions

import (
	"context"
	"reflect"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// playCapsTTL bounds how long a device's declared playback caps stand in for
// it on detail pages. Apps re-declare on every PlaybackInfo, so a device that
// still plays keeps its entry fresh; a long-idle one stops warming.
const playCapsTTL = 7 * 24 * time.Hour

// maxRememberedPlayCaps bounds the in-memory table; the stalest entry goes.
const maxRememberedPlayCaps = 4096

type rememberedPlayCaps struct {
	failedVideo     map[string]startupVideoFailure
	failureIdentity string
	changed         time.Time
	caps            core.ClientCaps
	at              time.Time
	stored          time.Time // when this declaration was last written to the database
}

var _ frontend.DetailWarmer = (*Broker)(nil)

// playCaps applies the broker's surface identity and owner limits to a
// client's declared caps. Plan and every warm-up use it, so a warm entry is
// keyed and profiled exactly like the Prepare that later takes it.
func (b *Broker) playCaps(v *core.Viewer, protocol frontend.Protocol, device core.Device, caps core.ClientCaps) core.ClientCaps {
	caps = copyRequest(frontend.PlanRequest{Caps: caps}).Caps
	caps.Protocol = protocol
	caps.ClientID = clientKey(protocol, device)
	// Source ranking and the no-encode preflight must see the same range
	// declaration that delivery negotiation will use after probing.
	if protocol == "jellyfin" || protocol == "emby" {
		caps = applyProfileRangeCaps(caps)
	}
	if caps.Remote && b.deps.RemoteBitrateLimit != nil {
		if limit := b.deps.RemoteBitrateLimit(); limit > 0 && (caps.MaxBitrateKbps == 0 || limit < caps.MaxBitrateKbps) {
			caps.MaxBitrateKbps = limit
		}
	}
	if v != nil && b.deps.BitrateLimit != nil {
		if limit := b.deps.BitrateLimit(v); limit > 0 && (caps.MaxBitrateKbps == 0 || limit < caps.MaxBitrateKbps) {
			caps.MaxBitrateKbps = limit
		}
	}
	b.stampViewerTranscoding(v, &caps)
	return caps
}

// warmDiscarder is implemented by playback managers that can drop a warm
// entry before Prepare would take it.
type warmDiscarder interface {
	DiscardWarm(user *core.User, caps core.ClientCaps, key core.RatingKey)
}

// capsWiden reports whether a new declaration allows something the earlier
// one did not (core.ClientCaps.Widens). A warm pick made under the earlier
// caps may then be lower than what Play would select now. Narrower caps are
// safe: Prepare's own acceptance check rejects a warm release the device
// cannot play.
func capsWiden(next, prev core.ClientCaps) bool { return next.Widens(prev) }

// rememberPlayCaps keeps the latest declared caps (before owner limits) of
// one viewer's device on one surface. When the declaration widened since the
// detail page warmed key, that warm entry is dropped before Prepare.
func (b *Broker) rememberPlayCaps(ctx context.Context, viewer *core.Viewer, protocol frontend.Protocol, device core.Device, key core.RatingKey, caps core.ClientCaps) {
	if viewer == nil || device.ID == "" || len(device.ID) > 1024 {
		return
	}
	if prev, ok := b.rememberedPlayCaps(ctx, viewer.ID, protocol, device.ID); ok && capsWiden(caps, prev) {
		if d, ok := b.deps.Playback.(warmDiscarder); ok {
			d.DiscardWarm(viewer, b.playCaps(viewer, protocol, device, prev), key)
		}
	}
	b.storePlayCaps(ctx, viewer.ID, protocol, device.ID, caps)
}

// A new app version can arrive on a play without a fresh profile declaration.
func (b *Broker) refreshStartupClientVersion(ctx context.Context, viewer int64, protocol frontend.Protocol, device, version string) {
	if device == "" || len(device) > 1024 {
		return
	}
	if caps, ok := b.rememberedPlayCaps(ctx, viewer, protocol, device); ok && caps.Version != version {
		caps.Version = version
		b.storePlayCaps(ctx, viewer, protocol, device, caps)
	}
}

// storePlayCaps remembers a declaration and writes it to the database when
// it changed or its stored time is older than playCapsRewrite.
func (b *Broker) storePlayCaps(ctx context.Context, viewer int64, protocol frontend.Protocol, device string, caps core.ClientCaps) {
	caps = copyRequest(frontend.PlanRequest{Caps: caps}).Caps
	identity := startupCapsIdentity(caps)
	key := deviceKey{viewer: viewer, protocol: protocol, device: device}
	b.mu.Lock()
	now := b.deps.Now()
	if b.playCapsByDevice == nil {
		b.playCapsByDevice = make(map[deviceKey]rememberedPlayCaps)
	}
	prev, had := b.playCapsByDevice[key]
	if !had && len(b.playCapsByDevice) >= maxRememberedPlayCaps {
		var oldest deviceKey
		var at time.Time
		for k, e := range b.playCapsByDevice {
			if at.IsZero() || e.at.Before(at) {
				oldest, at = k, e.at
			}
		}
		delete(b.playCapsByDevice, oldest)
	}
	stored := prev.stored
	write := !had || stored.IsZero() || now.Sub(stored) >= playCapsRewrite ||
		prev.failureIdentity != identity || !reflect.DeepEqual(prev.caps, caps)
	if write {
		stored = now
	}
	if prev.failureIdentity != identity {
		prev.failedVideo = nil
		prev.changed = now
	}
	b.playCapsByDevice[key] = rememberedPlayCaps{caps: caps, at: now, stored: stored,
		failedVideo: prev.failedVideo, failureIdentity: identity, changed: prev.changed}
	b.mu.Unlock()
	if write {
		b.persistPlayCaps(ctx, key, caps, now)
	}
}

// rememberedPlayCaps returns a device's declaration from memory, or from the
// database after a restart, within playCapsTTL of when it was declared.
func (b *Broker) rememberedPlayCaps(ctx context.Context, viewer int64, protocol frontend.Protocol, device string) (core.ClientCaps, bool) {
	key := deviceKey{viewer: viewer, protocol: protocol, device: device}
	b.mu.Lock()
	e, ok := b.playCapsByDevice[key]
	b.mu.Unlock()
	if ok && !e.at.IsZero() && b.deps.Now().Sub(e.at) <= playCapsTTL {
		return copyRequest(frontend.PlanRequest{Caps: e.caps}).Caps, true
	}
	caps, at, ok := b.loadPlayCaps(ctx, key)
	if !ok {
		return core.ClientCaps{}, false
	}
	b.mu.Lock()
	if b.playCapsByDevice == nil {
		b.playCapsByDevice = make(map[deviceKey]rememberedPlayCaps)
	}
	if cur, ok := b.playCapsByDevice[key]; !ok || cur.at.Before(at) {
		if !ok && len(b.playCapsByDevice) >= maxRememberedPlayCaps {
			b.mu.Unlock()
			return copyRequest(frontend.PlanRequest{Caps: caps}).Caps, true
		}
		b.playCapsByDevice[key] = rememberedPlayCaps{caps: copyRequest(frontend.PlanRequest{Caps: caps}).Caps, at: at, stored: at, failureIdentity: startupCapsIdentity(caps)}
	}
	b.mu.Unlock()
	return caps, true
}

// WarmDetail implements frontend.DetailWarmer. Jellyfin can warm from
// inferred caps when a detail request explicitly asks for media sources.
// A declaration is preferred when the device's network locality still matches.
//
// With Intent.ExactVersion, Version is the scoped handle of a non-Auto version
// the viewer is about to play (Jellyfin Web reads its item right before
// Play). That version's source check runs ahead instead (precheckVersion);
// no warm entry is made, so Auto's warm-up and Auto plays are unchanged.
func (b *Broker) WarmDetail(ctx context.Context, req frontend.PlanRequest) bool {
	if req.Protocol == "" || b.policy(req.Protocol).ExternalAdmission || req.Device.ID == "" || req.Viewer == nil || req.Item == 0 || req.Channel != "" || req.Intent.Hints != nil {
		return false
	}
	exact := req.Version != ""
	if exact && (!req.Intent.ExactVersion || req.Intent.AutoVersion || b.deps.DB == nil) {
		return false
	}
	warm, ok := b.deps.Playback.(core.Prewarmer)
	pre, preOK := b.deps.Playback.(core.VersionPrechecker)
	if (!exact && !ok) || (exact && !preOK) {
		return false
	}
	v, err := b.viewer(ctx, req.Viewer)
	if err != nil {
		return false
	}
	declared, ok := b.rememberedPlayCaps(ctx, v.ID, req.Protocol, req.Device.ID)
	if req.Intent.DeclaredCaps || (!ok && req.Protocol == "jellyfin" && req.Intent.ReadTracks) {
		declared, ok = req.Caps, true
	}
	if !ok || declared.Remote != req.Caps.Remote {
		return false
	}
	if req.Caps.ClientIP != "" {
		declared.ClientIP = req.Caps.ClientIP
	}
	if v, err = b.confirmPreview(ctx, v, declared, true); err != nil {
		return false
	}
	lookup := b.deps.MediaLookup
	if lookup == nil {
		lookup = b.deps.Lookup
	}
	title, err := lookup(core.WithLiveApp(ctx, string(req.Protocol)), v, req.Device, req.Item)
	if err != nil || title == nil || title.Key != req.Item || (title.Type != core.TypeMovie && title.Type != core.TypeEpisode) || b.titleUnreleased(ctx, title) {
		return false
	}
	if req.Intent.DeclaredCaps {
		b.rememberPlayCaps(ctx, v, req.Protocol, req.Device, req.Item, declared)
	}
	if b.deps.VersionDiscoveryOnPlay != nil && b.deps.VersionDiscoveryOnPlay(ctx, req.Protocol, v, title) {
		return false
	}
	caps := b.playCaps(v, req.Protocol, req.Device, declared)
	if exact {
		return b.precheckVersion(ctx, pre, v, title, req, caps)
	}
	return warm.Prewarm(context.WithoutCancel(ctx), v, req.Item, caps, core.PrewarmOptions{
		Reason: core.PrewarmDetail, PlayIntent: true, MetadataOnly: true,
	})
}

// precheckVersion runs a picked version's source check ahead of its Play.
// The handle must still name req.Item (and req.ResolvedRelease, when the
// caller resolved it) on this surface. The release checked is the one Plan
// opens for that handle: the release the viewer's menu showed for it, or
// for a slot shown before any release filled it, the slot's current local
// pick, recovered exactly as Plan recovers it.
func (b *Broker) precheckVersion(ctx context.Context, pre core.VersionPrechecker, v *core.Viewer, title *core.Title, req frontend.PlanRequest, caps core.ClientCaps) bool {
	h := b.versionHandles(req.Protocol)
	scope := frontend.VersionScope{Viewer: v, Device: req.Device, Protocol: req.Protocol, Caps: req.Caps}
	ctx = frontend.WithQuietIdentity(ctx)
	release := req.ResolvedRelease
	if release != "" {
		if len(release) > 512 || h.verifyResolvedVersion(ctx, scope, req.Item, req.Version, release) != nil {
			return false
		}
	} else {
		item, selector, err := h.resolveItemVersion(ctx, scope, req.Item, req.Version, true)
		if err != nil || item != req.Item {
			return false
		}
		release = selector
	}
	if release == "" || core.IsAutoVersionSelector(release) {
		return false
	}
	shown := b.shownVersionOffer(req.Protocol, v.ID, req.Device.ID, normalizeVersionHandle(req.Version))
	if core.IsExplicitVersionSlotSelector(release) && shown.Release.ID == "" && b.deps.ProjectVersionSlots != nil {
		local := core.WithLocalResponse(core.WithColdDetail(ctx, title.Key))
		slots, _ := b.deps.ProjectVersionSlots(local, core.ResolveRequest{Title: title, Client: caps, User: v}, core.MaxVariants, true)
		for _, slot := range slots {
			if slot.ID == release {
				shown = slot
				break
			}
		}
	}
	offer := shown.Release
	if offer.ID != "" && (core.IsExplicitVersionSlotSelector(offer.ID) || core.IsAutoVersionSelector(offer.ID) ||
		(!core.IsExplicitVersionSlotSelector(release) && offer.ID != release)) {
		offer = core.Release{} // a placeholder, or another release than the handle names
	}
	return pre.PrecheckVersion(context.WithoutCancel(ctx), v, req.Item, caps, release, offer)
}
