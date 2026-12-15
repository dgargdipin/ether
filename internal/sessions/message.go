package sessions

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// MaxSessionMessage bounds a message shown on a player, the same bound
// Command applies to CommandMessage.
const MaxSessionMessage = 4096

// MessagePlayback shows text on every local broker session fed by the
// playback source playID (the ID owner Activity lists), or whose own
// session ID is playID. It publishes the same SessionCommand a remote
// control CommandMessage does: Jellyfin and Emby show it as DisplayMessage,
// Silo as display_message. Plex has no way to show it. actorID is the
// viewer sending it (the owner from the console); 0 sends it as the
// session's own viewer, as the server's limit warnings do. It returns the
// sessions it reached.
func (b *Broker) MessagePlayback(ctx context.Context, playID string, actorID int64, text string) []frontend.Session {
	return b.MessagePlaybackSticky(ctx, playID, actorID, text, false)
}

// MessagePlaybackSticky is MessagePlayback with the choice of a message
// that stays up until dismissed (sticky).
func (b *Broker) MessagePlaybackSticky(ctx context.Context, playID string, actorID int64, text string, sticky bool) []frontend.Session {
	if b == nil || b.deps.Events == nil || !validMessage(text) {
		return nil
	}
	targets := b.PlaybackSessions(playID)
	b.MessageSessions(ctx, targets, actorID, text, sticky)
	return targets
}

// PlaybackSessions lists the local sessions MessagePlayback would reach for
// playID. A caller stopping a stream looks them up first, so it can still
// message them once the stop has detached them from playID.
func (b *Broker) PlaybackSessions(playID string) []frontend.Session {
	if b == nil || playID == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var targets []frontend.Session
	for _, s := range b.sessions {
		if s.playID == playID || s.public.ID == playID {
			targets = append(targets, s.public)
		}
	}
	return targets
}

// MessageSessions shows text on the given sessions, as MessagePlayback does.
func (b *Broker) MessageSessions(ctx context.Context, targets []frontend.Session, actorID int64, text string, sticky bool) {
	if b == nil || b.deps.Events == nil || !validMessage(text) {
		return
	}
	for _, target := range targets {
		actor := actorID
		if actor <= 0 {
			actor = target.ViewerID
		}
		cmd := frontend.Command{Kind: frontend.CommandMessage, Message: text, Sticky: sticky}
		b.publish(ctx, frontend.Event{Type: "SessionCommand", ViewerID: target.ViewerID, ActorViewerID: actor, SessionID: target.ID, TargetProtocol: target.Protocol, TargetDeviceID: target.Device.ID, Command: &cmd})
	}
}

func validMessage(text string) bool {
	return text != "" && len(text) <= MaxSessionMessage
}
