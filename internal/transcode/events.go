package transcode

import (
	"github.com/braedonsaunders/ether/internal/events"
)

// WithEvents configures the domain event bus for transcode events such as
// hardware-to-software fallback notifications.
func WithEvents(bus *events.Bus) Option {
	return func(o *options) { o.events = bus }
}

func (s *Session) emitTranscodeFallback(fromHWAccel, toEncoder, reason string) {
	if s != nil {
		s.m.emitTranscodeFallback(s.id, fromHWAccel, toEncoder, reason)
	}
}

func (m *Manager) emitTranscodeFallback(sessionID, fromHWAccel, toEncoder, reason string) {
	m.publishTranscodeFallback(sessionID, fromHWAccel, toEncoder, "", reason, fallbackDiagnostics{})
}

func (m *Manager) publishTranscodeFallback(sessionID, fromHWAccel, toEncoder, toHWAccel, reason string, diag fallbackDiagnostics) {
	if m == nil || m.opts.events == nil {
		return
	}
	if toEncoder == "" {
		toEncoder = "libx264"
	}
	if fromHWAccel == "" {
		fromHWAccel = "hardware"
	}
	active := int(m.activeTranscodes.Load())
	if active < 0 {
		active = 0
	}
	_ = m.opts.events.PublishTyped(
		events.EventPlaybackTranscodeFallback,
		events.PlaybackTranscodeFallbackPayload{
			SessionID:        sessionID,
			FromHWAccel:      fromHWAccel,
			ToEncoder:        toEncoder,
			ToHWAccel:        toHWAccel,
			Reason:           reason,
			ActiveTranscodes: active,
			SourceVideo:      diag.sourceVideo,
			FFmpegArgs:       diag.ffmpegArgs,
			FFmpegError:      diag.ffmpegError,
		},
		events.WithCorrelation(events.Correlation{SessionID: sessionID}),
	)
}
