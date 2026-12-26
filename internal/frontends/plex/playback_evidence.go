package plex

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type noPlaybackDelivery struct{}

func suppressTimelineWatch(ctx context.Context) bool {
	suppressed, _ := ctx.Value(noPlaybackDelivery{}).(bool)
	return suppressed
}

// A viewer, device and title can have encoder bindings left from an earlier
// attempt. Only the current attempt can supply or veto timeline evidence.
func (s *Server) timelineDeliveryTranscodes(pr *Request, key frontend.RatingKey, ps *frontend.PlaySession, tids []string) []*transcodeEntry {
	if len(tids) == 0 {
		return nil
	}
	deliveredDirect := ps != nil && ps.Decision == frontend.DecisionDirectPlay &&
		(ps.RedirectConfirmed() || ps.DeliveredOutput != nil && ps.DeliveredOutput.Decision == frontend.DecisionDirectPlay)
	var current []*transcodeEntry
	for _, id := range tids {
		e, ok := s.transcodes.get(id)
		if !ok {
			// It disappeared after the index read. Keep the conservative
			// delivery check until a later timeline sees the new bindings.
			current = append(current, &transcodeEntry{id: id})
			continue
		}
		if s.playbackOwners.Stale(pr.User.ID, pr.ClientID, key, e.playbackID) ||
			deliveredDirect && e.playID != "" && e.playID != ps.ID {
			continue
		}
		current = append(current, e)
	}
	return current
}

// playbackNeverDelivered uses output evidence for conversions: ffmpeg can read
// megabytes of source headers without delivering a single playable segment.
// No active source is deliberately inconclusive: Plex can sync offline views.
func (s *Server) playbackNeverDelivered(ps *frontend.PlaySession, encoders []*transcodeEntry, position time.Duration, state string) bool {
	if ps != nil && ps.Experience != nil && ps.Experience.StartFailure != "" {
		return true
	}
	// Pending, failed, or unobservable conversions have no delivery proof.
	converted := false
	for _, entry := range encoders {
		// A decision reserves a binding even for direct play. Until an encoder
		// starts, that binding uses the source's delivered-byte evidence. A client
		// can also ignore a planned conversion and read the original: the source
		// reports direct play only once its own bytes went to the client.
		if !entry.started && entry.failErr == nil &&
			(entry.decision.Kind == frontend.DecisionDirectPlay || ps != nil && ps.Decision == frontend.DecisionDirectPlay) {
			continue
		}
		converted = true
		if out, ok := s.plexHLSSession(entry.id); ok {
			if delivered, ok := out.(frontend.PlaybackDeliveredSession); ok {
				if delivered.PlaybackDelivered() {
					return false
				}
			}
		}
	}
	if converted {
		return true
	}
	if ps == nil || ps.MediaDelivered() {
		return false
	}
	return !ps.SourceRedirectPending || !frontend.ConfirmMediaRedirect(s.playback(), ps.ID, position, state)
}
