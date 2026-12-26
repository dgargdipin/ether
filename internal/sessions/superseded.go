package sessions

import (
	"context"
	"crypto/subtle"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/state"
)

// Caller holds b.mu. Keeping a bounded tombstone makes late progress and
// duplicate stops harmless without retaining grants or upstream credentials.
func (b *Broker) rememberRetiredLocked(s *brokerSession) {
	s.uploadReservation.Release()
	b.releaseIndependentPlayer(s)
	now := b.deps.Now()
	for id, r := range b.retired {
		if !r.until.After(now) {
			delete(b.retired, id)
		}
	}
	if len(b.retired) >= 4096 {
		for id := range b.retired {
			delete(b.retired, id)
			break
		}
	}
	b.retired[s.public.ID] = retiredSession{viewerID: s.public.ViewerID, protocol: s.public.Protocol, deviceID: s.public.Device.ID, item: s.public.Item, until: now.Add(2 * time.Hour)}
}

func (b *Broker) releaseIndependentPlayer(s *brokerSession) {
	if s.playbackID != "" {
		b.owners.releaseFor(s.ownerSurface(), s.public.ViewerID, s.clientID, s.public.Item, s.playbackID)
		if b.policy(s.public.Protocol).ExternalAdmission {
			b.owners.releaseFor("", s.public.ViewerID, s.clientID, s.public.Item, s.playbackID)
		}
	}
}

// collectSupersededLocked keeps one active playback for a viewer, surface and
// device, except independent raw reads and sibling multiview tiles. A playback
// outside the group still supersedes the whole group, and re-tuning the same
// tile replaces only that tile.
func (b *Broker) collectSupersededLocked(replacement *brokerSession) []*brokerSession {
	var old []*brokerSession
	for id, s := range b.sessions {
		if id == replacement.public.ID || s.public.ViewerID != replacement.public.ViewerID || s.clientID != replacement.clientID {
			continue
		}
		if replacement.public.StaticRead && (!s.public.StaticRead || s.public.Item != replacement.public.Item) {
			continue
		}
		if replacement.public.Protocol == "webdav" && s.public.Item != replacement.public.Item {
			continue
		}
		if s.public.Protocol == "plex" && replacement.public.Protocol == "plex" &&
			s.public.Item != replacement.public.Item && separatePlexPlayers(s, replacement) {
			continue
		}
		if replacement.multiviewGroup != "" && s.multiviewGroup == replacement.multiviewGroup && s.multiviewTile != replacement.multiviewTile {
			continue
		}
		if s.public.Item == replacement.public.Item && !s.live && !replacement.live {
			if s.public.StaticRead || s.discAuthored || replacement.discAuthored {
				continue
			}
			if s.confirmedPlayback && s.playbackID != "" && replacement.playbackID != "" &&
				s.playbackID != replacement.playbackID && s.public.Protocol == replacement.public.Protocol {
				b.owners.retainFor(s.ownerSurface(), s.public.ViewerID, s.clientID, s.public.Item, s.playbackID)
				if b.policy(s.public.Protocol).ExternalAdmission {
					b.owners.retainFor("", s.public.ViewerID, s.clientID, s.public.Item, s.playbackID)
				}
				continue
			}
		}
		b.markSupersededLocked(id, s)
		old = append(old, s)
	}
	return old
}

// retireAppleTVPredecessors runs at encoder start under the broker owner
// gate. A decision alone can be speculative, but a native Apple TV encoder
// start replaces the device's preceding delivery of the same title.
func (b *Broker) retireAppleTVPredecessors(ctx context.Context, current *brokerSession, playID string) error {
	b.mu.Lock()
	if b.closed || b.sessions[current.public.ID] != current || current.playID != playID {
		b.mu.Unlock()
		return core.ErrNotAvailable
	}
	var old []*brokerSession
	if current.public.Device.ID != "" && !current.live && !current.discAuthored && !current.public.StaticRead {
		for id, s := range b.sessions {
			if s == current || s.public.ViewerID != current.public.ViewerID || s.clientID != current.clientID ||
				s.public.Device.ID != current.public.Device.ID || s.public.Item != current.public.Item ||
				s.live || s.discAuthored || s.public.StaticRead || s.public.StartedAt.After(current.public.StartedAt) ||
				!plexAppleTVClient(string(s.public.Protocol), s.caps) {
				continue
			}
			b.markSupersededLocked(id, s)
			old = append(old, s)
		}
	}
	b.mu.Unlock()
	b.finishSuperseded(ctx, old, playID)
	return ctx.Err()
}

func (b *Broker) markSupersededLocked(id string, s *brokerSession) {
	delete(b.sessions, id)
	b.rememberRetiredLocked(s)
	r := b.retired[id]
	r.grant, r.replacedAt = s.grant, b.deps.Now()
	b.retired[id] = r
}

// retireAbandonedSources closes delivery attempts that have no remaining
// broker binding. Plex can open these sources while selecting or retrying a
// part. Serving a buffer (or inheriting a pause at the resume offset) does
// not establish that a player ever played the source.
// The caller holds the owner gate, which also serializes plan and session leases.
func (b *Broker) retireAbandonedSources(current *brokerSession, opened time.Time) {
	if current.clientID == "" || current.live || current.discAuthored || current.public.StaticRead || current.public.Protocol == "webdav" {
		return
	}
	// These sessions may live outside the broker's lease table. Snapshot
	// playback outside b.mu, then check leases before stopping a source.
	for _, s := range b.deps.Playback.Sessions() {
		if s == nil || s.ID == current.playID || s.UserID != current.public.ViewerID ||
			s.ClientID != current.clientID || s.Key != current.public.Item || s.Client.Protocol != current.public.Protocol ||
			s.IndependentRead || s.Client.StaticRead || s.PlaybackGroup != "" || s.LiveChannel != nil ||
			(s.PreparedOnly && !s.MediaDelivered() && s.ViewerState == "") ||
			s.StartedAt.After(opened) || s.Watched > 0 || s.ViewerState == "playing" {
			continue
		}
		b.mu.Lock()
		inUse := b.sourceLeases[s.ID] != nil
		if !inUse {
			for _, entry := range b.sessions {
				if entry.playID == s.ID {
					inUse = true
					break
				}
			}
		}
		b.mu.Unlock()
		if !inUse {
			b.deps.Playback.Stop(s.ID)
		}
	}
}

func separatePlexPlayers(a, b *brokerSession) bool {
	// Vela and Mave share a device ID across players (music and video in one
	// browser). Their Plex decisions and starts identify the delivery, with
	// the playback ID sent later on timelines, so a start in one player must
	// leave the other playing. Every other Plex client is one player per
	// device: a new title replaces the old one, as PMS does, even when the
	// client never reports the old one stopped.
	webPlayer := func(product string) bool {
		return strings.EqualFold(product, "Vela") || strings.EqualFold(product, "Mave")
	}
	return webPlayer(a.public.Device.Product) && webPlayer(b.public.Device.Product)
}

func (b *Broker) finishSuperseded(ctx context.Context, entries []*brokerSession, newSource string) {
	for _, old := range entries {
		b.mu.Lock()
		reads := slices.Clone(old.servingReads)
		b.mu.Unlock()
		waitReadRetirement(reads)
		if old.trickplay != nil {
			old.trickplay.Close(true)
		}
		b.mu.Lock()
		transfers := b.lazyTransfers[old.public.ID]
		delete(b.lazyTransfers, old.public.ID)
		b.mu.Unlock()
		for _, cancel := range transfers {
			cancel()
		}
		b.bindings.Remove(old.public.ID)
		if b.cluster != nil {
			if err := b.cluster.store.remove(ctx, old.public.ID); err != nil && b.deps.OnEventError != nil {
				b.deps.OnEventError(err)
			}
			b.cluster.announceRetired(ctx, old)
		}
		b.cleanupSampleReceipt(ctx, old)
		if old.live {
			retired := true
			if old.playID != newSource && b.deps.Live != nil {
				// The Live TV service may already have superseded this exact tune.
				if err := b.deps.Live.Stop(ctx, &core.Viewer{ID: old.public.ViewerID}, old.playID); err != nil && !errors.Is(err, core.ErrNotFound) {
					retired = false
					if b.deps.OnEventError != nil {
						b.deps.OnEventError(err)
					}
				}
			}
			b.settleRetirement(context.WithoutCancel(ctx), old, retired)
		} else {
			if old.sourcePinned {
				if pins, ok := b.deps.Playback.(core.PlaybackRevisionPin); ok {
					pins.UnpinSourceRevision(old.playID)
				}
			}
			b.mu.Lock()
			stopSource := b.releaseSessionSourceLocked(old.playID)
			b.mu.Unlock()
			if old.playID == newSource {
				stopSource = false
			}
			if err := b.retireBackends(ctx, old, stopSource); err != nil && b.deps.OnEventError != nil {
				b.deps.OnEventError(err)
			}
		}
		b.publish(ctx, activePlaybackEvent("SessionStopped", old, nil))
	}
}

// retiredAccess keeps late reports harmless while preserving viewer/device
// authorization for the short-lived supersession history.
func (b *Broker) retiredAccess(ctx context.Context, a frontend.SessionAccess, id string) (core.RatingKey, bool, error) {
	b.mu.Lock()
	r, ok := b.retired[id]
	if ok && !r.until.After(b.deps.Now()) {
		delete(b.retired, id)
		ok = false
	}
	b.mu.Unlock()
	if !ok {
		return 0, false, nil
	}
	v, err := b.viewer(ctx, a.Viewer)
	if err != nil {
		return 0, false, err
	}
	owner := a.Owner && v.IsOwner && !v.Delegated
	if a.Owner && !owner {
		return 0, false, core.ErrUnauthorized
	}
	if !owner && (v.ID != r.viewerID || a.Protocol != r.protocol || a.Device.ID == "" || a.Device.ID != r.deviceID) {
		return 0, false, core.ErrUnauthorized
	}
	return r.item, true, nil
}

// reuseDirectFileSession keeps the device's direct-file session when a new
// open would direct-play the very same source again. Native players switch
// audio and subtitle tracks of a direct-played file locally, yet some (Fladder
// on Android) still post a fresh PlaybackInfo for the switch and keep reading
// the file URL they already have. Superseding interrupted those reads, so the
// player paused for good, and its later progress and stop reports named a
// session that never streamed, so the resume position was lost. Jellyfin
// never ends a static stream on PlaybackInfo; the same request now updates
// and returns the session that is playing. The caller holds the owner gate.
func (b *Broker) reuseDirectFileSession(v *core.Viewer, req frontend.OpenRequest, p brokerPlan, ps *core.PlaySession) (frontend.Session, bool) {
	if !b.policy(req.Protocol).ReopenKeepsDirectFile || p.external || p.live || p.request.Multiview != nil || p.decision.Kind != core.DecisionDirectPlay || ps == nil {
		return frontend.Session{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return frontend.Session{}, false
	}
	for _, s := range b.sessions {
		if s.live || s.restored || s.public.StaticRead != p.request.Caps.StaticRead || s.multiviewGroup != "" || s.format != frontend.StreamDirect || s.playID != ps.ID ||
			s.public.ViewerID != v.ID || s.public.Protocol != req.Protocol || s.clientID != p.request.Caps.ClientID ||
			s.public.Device.ID != req.Device.ID || s.public.Item != p.request.Item {
			continue
		}
		// A different client playback (its own session or playback id) is a
		// new play, not a track switch inside this one.
		if (p.request.Intent.ClientSessionID != "" && p.request.Intent.ClientSessionID != s.deliverySession) ||
			(p.request.Intent.PlaybackID != "" && p.request.Intent.PlaybackID != s.playbackID) {
			continue
		}
		s.versionAdmission = p.versionAdmission
		s.opts = p.request.Intent.Options
		s.decision = p.decision
		if p.request.Intent.PlaybackInfoPlay {
			s.playbackInfoAt = b.deps.Now()
		}
		s.manualSubtitle = s.manualSubtitle || p.request.Intent.SubtitleSet || (p.request.Intent.Hints != nil && p.request.Intent.Hints.ManualSubtitle)
		if entry, ok := b.bindings.Get(s.public.ID); ok {
			entry.Requested, entry.Opts, entry.Decision, entry.UpdatedAt = p.request.Intent, s.opts, s.decision, b.deps.Now()
			b.bindings.Put(entry)
		}
		return copySession(s.public), true
	}
	return frontend.Session{}, false
}

// collectStaleQueuedLocked retires the device's earlier queued item that never
// played when a newer one is queued; the playing session stays.
func (b *Broker) collectStaleQueuedLocked(replacement *brokerSession) []*brokerSession {
	var old []*brokerSession
	for id, s := range b.sessions {
		if !s.queued || id == replacement.public.ID || s.public.ViewerID != replacement.public.ViewerID || s.clientID != replacement.clientID {
			continue
		}
		delete(b.sessions, id)
		b.rememberRetiredLocked(s)
		old = append(old, s)
	}
	return old
}

// activateQueued makes a queued next item the device's playback once it is
// observed playing: it takes ownership and supersedes the session that was
// playing (which has ended by now on a gapless client). A no-op for any other
// session.
func (b *Broker) activateQueued(ctx context.Context, id string) error {
	b.mu.Lock()
	s, ok := b.sessions[id]
	if !ok || !s.queued || b.closed {
		b.mu.Unlock()
		return nil
	}
	if b.cluster != nil && !b.policy(s.public.Protocol).ExternalAdmission {
		var outgoing []string
		for _, old := range b.sessions {
			if old.public.ViewerID == s.public.ViewerID && old.clientID == s.clientID && queuedHandover(old, s) {
				outgoing = append(outgoing, old.public.ID)
			}
		}
		b.mu.Unlock()
		promoted, err := b.cluster.store.promoteQueued(ctx, s.public, outgoing, b.deps.Now())
		if err != nil || !promoted {
			return err
		}
		b.mu.Lock()
		if b.closed || b.sessions[id] != s {
			b.mu.Unlock()
			return nil
		}
	}
	s.queued = false
	b.owners.BindFor("broker", s.public.ViewerID, s.clientID, s.public.Item, s.playbackID, s.playID, true, b.deps.Now())
	superseded := b.collectSupersededLocked(s)
	// The item it follows plays out beside it (a crossfade) for a short while:
	// it stays, demoted, until its stop or the handover ends.
	var outgoing, retire []*brokerSession
	for _, old := range superseded {
		if queuedHandover(old, s) {
			old.outgoing = true
			delete(b.retired, old.public.ID)
			b.sessions[old.public.ID] = old
			outgoing = append(outgoing, old)
		} else {
			retire = append(retire, old)
		}
	}
	b.bumpNonGroupEpochLocked(s.public.ViewerID, s.clientID)
	b.mu.Unlock()
	b.finishSuperseded(ctx, retire, s.playID)
	for _, old := range outgoing {
		b.completeOutgoing(ctx, old)
		id, successor := old.public.ID, s.playID
		afterHandover(OutgoingHandover, func() { b.retireOutgoing(context.WithoutCancel(ctx), id, successor) })
	}
	if b.cluster != nil {
		b.cluster.ownershipChanged(ctx)
	}
	return nil
}

func queuedHandover(old, next *brokerSession) bool {
	return !old.live && !old.queued && !old.outgoing && old.multiviewGroup == "" && old.public.Item != next.public.Item
}

// replacedGrace is how long a superseded session's media URLs answer
// "replaced, retry" instead of 404.
const replacedGrace = 30 * time.Second

// replacedMedia reports whether a media request names a session that a newer
// playback on the same device replaced moments ago. Jellyfin clients switch
// tracks of a transcode by posting PlaybackInfo and only then load the new
// URL; the old session ends inside that request, so the player's next
// segment request on the old URL got a 404. Media3 treats 404 as fatal
// ("Source error, response code 404": Wholphin paused and then failed on a
// subtitle switch), but retries other failures. A 409 with Retry-After lets
// it retry the old URL until the app has swapped to the new one; nothing is
// served from the retired session.
func (b *Broker) replacedMedia(id, grant string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.retired[id]
	return ok && !r.replacedAt.IsZero() && r.grant != "" && subtle.ConstantTimeCompare([]byte(r.grant), []byte(grant)) == 1 && b.deps.Now().Sub(r.replacedAt) < replacedGrace
}

// OutgoingHandover is how long an item a queued successor took over may keep
// playing out (a crossfade) before Ether retires it.
const OutgoingHandover = frontend.QueuedHandover

// afterHandover schedules a handover's end (tests run it by hand).
var afterHandover = func(d time.Duration, fn func()) { time.AfterFunc(d, fn) }

// completeOutgoing records the item a queued successor took over as played
// through: the client moved on to the next item at its end.
func (b *Broker) completeOutgoing(ctx context.Context, s *brokerSession) {
	duration := time.Duration(0)
	if source, ok := b.deps.Playback.Session(s.playID); ok && source != nil {
		duration = source.Info.Duration
	}
	ctx = state.WithOrigin(ctx, state.Origin{Surface: s.public.Protocol, SessionID: s.public.ID, ClientID: s.public.Device.ID})
	if err := RecordProgress(ctx, b.deps.Progress, s.public.ViewerID, s.public.Item, duration, duration, "explicit-complete"); err != nil && b.deps.OnEventError != nil {
		b.deps.OnEventError(err)
	}
}

// adoptOutgoing applies a handover elected by a different broker. The caller
// holds the owner gate so a report cannot change the outgoing progress.
func (b *Broker) adoptOutgoing(ctx context.Context, id string, deadline time.Time) {
	b.mu.Lock()
	s := b.sessions[id]
	if b.closed || s == nil || s.outgoing {
		b.mu.Unlock()
		return
	}
	s.outgoing = true
	b.mu.Unlock()
	b.completeOutgoing(ctx, s)
	delay := deadline.Sub(b.deps.Now())
	afterHandover(max(0, delay), func() { b.retireOutgoing(context.WithoutCancel(ctx), id, "") })
}

// retireOutgoing ends a handed-over item still playing out when its handover
// is over; a stop already ended it.
func (b *Broker) retireOutgoing(ctx context.Context, id, successor string) {
	b.mu.Lock()
	s, ok := b.sessions[id]
	if !ok || !s.outgoing || b.closed {
		b.mu.Unlock()
		return
	}
	delete(b.sessions, id)
	b.rememberRetiredLocked(s)
	b.mu.Unlock()
	b.finishSuperseded(ctx, []*brokerSession{s}, successor)
}
