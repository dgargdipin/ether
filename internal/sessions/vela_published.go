package sessions

import (
	"context"
	"net/url"
	"strconv"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func (b *Broker) PublishedOutput(ctx context.Context, a frontend.SessionAccess, req frontend.PublishedOutputRequest) []frontend.PublishedRange {
	if a.Protocol != "vela" {
		return nil
	}
	id := req.SessionID
	u, err := url.Parse(req.MediaURL)
	if err != nil {
		return nil
	}
	s, _, err := b.accessSessionBinding(ctx, a, id, true, false)
	if err != nil || s.live || s.format != frontend.StreamHLS || u.Path != s.public.MediaPath || u.Path == "" {
		return nil
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || ps.SegmentStart < 0 {
		return nil
	}
	hs, _ := b.transcodeSession(id)
	output, ok := hs.(*transcode.Session)
	if !ok || output == nil {
		return nil
	}

	query := u.Query()
	fixed := query.Get("rendition")
	var capBps int
	if raw := query.Get("maxBitrate"); raw != "" {
		capBps, err = strconv.Atoi(raw)
		if err != nil || capBps <= 0 || !s.adaptiveHLS || fixed != "" {
			return nil
		}
	}
	// Stream replacements share the owner gate. Do not wait for one while
	// holding the Vela plan lock, or sample a partially installed output.
	unlock, ok := b.gates.TryAcquire(ownerGateKey(s.public.ViewerID, s.clientID))
	if !ok {
		return nil
	}
	defer unlock()
	// Re-read the stream binding after acquiring the gate.
	b.mu.Lock()
	current := b.sessions[id]
	matches := current != nil && current.playID == s.playID && current.format == s.format &&
		current.public.MediaPath == s.public.MediaPath && current.adaptiveHLS == s.adaptiveHLS &&
		current.streamPosition == s.streamPosition && current.audio == nil
	b.mu.Unlock()
	if currentOutput, _ := b.transcodeSession(id); !matches || currentOutput != output {
		return nil
	}
	return output.VelaPublishedOutput(s.adaptiveHLS, fixed, capBps, frontend.AdaptiveRungsAtOrBelow, req.Origin, ps.SegmentStart, req.Duration, req.AudioStream, req.Target, req.Accept)
}

func (s surface) PublishedOutput(ctx context.Context, a frontend.SessionAccess, req frontend.PublishedOutputRequest) []frontend.PublishedRange {
	if s.protocol == "vela" && a.Protocol == s.protocol {
		if port, ok := s.broker.(frontend.VelaPublishedOutput); ok {
			return port.PublishedOutput(ctx, a, req)
		}
	}
	return nil
}
