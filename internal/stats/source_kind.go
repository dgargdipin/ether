package stats

import "github.com/braedonsaunders/ether/internal/core"

// playSourceKind returns nil for a missing observation and an empty string
// pointer for an observed source that should clear any previous badge.
func playSourceKind(p *core.PlaySession) *string {
	if p == nil {
		return nil
	}
	if p.LiveChannel != nil {
		return new("")
	}
	if p.Resolution != nil {
		return new(p.Resolution.Release.PlaybackSourceKind())
	}
	// Playback events and cluster snapshots carry display fields only.
	if display := p.PlaybackSource; display != nil && display.SourceKind != nil {
		switch kind := *display.SourceKind; kind {
		case "", core.PlaybackSourceUsenet, core.PlaybackSourceTorrent:
			return &kind
		}
	}
	return nil
}
