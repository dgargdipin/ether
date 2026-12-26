package vela

import (
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// Use the existing same-source handoff for players staying on copy, including
// presentations whose copy timeline cannot safely share an ABR clock.
func (i *instance) adaptHLSCopy(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, s *playSession) (adapted, current bool) {
	d := &s.directDelivery
	now := time.Now()
	path := selectedPlaybackPath(s.plan, s.plan["paths"].([]object))
	if !s.canHandoff || !s.client.Features.AdaptiveHLS || s.channelID != "" || s.archive != nil ||
		s.commandActive || s.plan["serverHandoff"] == "completed" || path["transport"] != "hls" ||
		path["original"] == true || s.rungFor(path) != "" || pathBitrate(path) > 0 ||
		now.Sub(d.attempted) < 2*directBufferingWindow || s.media.Video() == nil ||
		(s.observedState != "playing" && s.observedState != "buffering") {
		return false, true
	}

	// Save observation identity across the unlocked host call. A newer report
	// can supersede this decision even when no seek or path change occurred.
	sequence := s.sequence
	var evidence frontend.HLSCopyDelivery
	var copying bool
	if !s.port(w, func() {
		if hs, ok := i.host.Sessions.TranscodeFor(r.Context(), s.id); ok {
			if source, ok := hs.(interface {
				CopyDeliveryPressure() (frontend.HLSCopyDelivery, bool)
			}); ok {
				evidence, copying = source.CopyDeliveryPressure()
			}
		}
	}) {
		return false, false
	}
	if !copying || sequence != s.sequence || s.commandActive {
		return false, true
	}
	mediaKbps := s.media.BitrateKbps
	if s.media.Size > 0 && s.media.Duration > 0 {
		mediaKbps = max(mediaKbps, int(float64(s.media.Size)*8/s.media.Duration.Seconds()/1000))
	}
	if evidence.At.IsZero() {
		// Buffering during startup and seek is normal. Give the player a
		// chance to request a lower rung itself before reopening the stream.
		if d.buffering.IsZero() || (!d.repeatedlyStalled(now) && now.Sub(d.buffering) < directBufferingWindow) {
			return false, true
		}
		evidence.At = now
		if rate := d.clientBps; rate > 0 && now.Sub(d.clientAt) <= directDeliveryGap {
			evidence.GoodputKbps = int(rate / 1000)
		}
	}
	evidence.MediaKbps = max(evidence.MediaKbps, mediaKbps)
	budget := evidence.GoodputKbps
	if budget <= 0 || budget >= evidence.MediaKbps {
		budget = evidence.PullKbps
	}
	if budget <= 0 {
		// Stall evidence warrants a lower opening even with a buffered proxy.
		// This guessed cap applies only to the current recovery.
		budget = min(12_000, max(1000, mediaKbps/2))
	}
	if !s.commandMu.TryLock() {
		return false, true
	}
	defer s.commandMu.Unlock()
	s.commandActive = true
	defer func() { s.commandActive = false }()
	d.attempted = now

	previous := path
	path = newAdaptivePath(path, adaptivePathID)
	for _, candidate := range s.plan["paths"].([]object) {
		if candidate["id"] == adaptivePathID {
			path = candidate
			break
		}
	}
	ok, err := i.switchPlaybackPath(w, r, v, s, path, s.position, max(300, budget*3/4)*1000, true, false, &evidence)
	if err == nil {
		return ok, ok
	}
	// StartStream can retire the copy before encoder admission fails. Reopen
	// the previous presentation on the same release and timeline position.
	ok, err = i.switchPlaybackPath(w, r, v, s, previous, s.position, pathBitrate(previous), false, false, nil)
	return ok && err == nil, ok || err != nil
}
