package sessions

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// WithManualSubtitleSource selects the current, started source for a device
// and keeps the owner gate through a short validation or publication callback.
func (b *Broker) WithManualSubtitleSource(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, target frontend.SubtitlePlaybackTarget, fn func(string, *core.PlaySession) error) error {
	viewer, err := b.viewer(ctx, a.Viewer)
	if err != nil {
		return err
	}
	if a.Device.ID == "" {
		if target.SessionID != "" || target.MediaSourceHandle != "" {
			return core.ErrUnauthorized
		}
		return fn("", nil)
	}
	clientID := clientKey(a.Protocol, a.Device)
	unlock, err := b.gates.Acquire(ctx, ownerGateKey(viewer.ID, clientID))
	if err != nil {
		return err
	}
	defer unlock()

	var source brokerSession
	b.mu.Lock()
	for _, live := range b.sessions {
		if live.public.ViewerID == viewer.ID && live.clientID == clientID && live.public.Device.ID == a.Device.ID &&
			live.public.Protocol == a.Protocol && live.public.Item == item && b.isCurrentStartedSource(live) {
			source = *live
			break
		}
	}
	b.mu.Unlock()

	if target.SessionID != "" && target.SessionID != source.public.ID {
		return core.ErrSourceChanged
	}
	if source.public.ID == "" {
		return fn("", nil)
	}
	if !source.matchesMediaSource(target.MediaSourceHandle, target.DefaultSource) {
		return core.ErrSourceChanged
	}
	if !b.neutralCurrent(ctx, &source) || !b.currentMediaPolicy(ctx, viewer, &source) {
		return core.ErrSourceChanged
	}
	ps, ok := b.deps.Playback.Session(source.playID)
	if !ok || ps == nil || ps.PreparedOnly || core.SourceRevision(ps) == "" || ps.UserID != viewer.ID || ps.Key != item ||
		(source.sourcePinned && core.SourceRevision(ps) != source.sourceETag) {
		return core.ErrSourceChanged
	}
	return fn(source.public.ID, ps)
}
