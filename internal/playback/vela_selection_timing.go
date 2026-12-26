package playback

import (
	"context"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (m *Manager) velaSelectionStage(ctx context.Context, s *session, stage string) func() {
	if s.caps.Protocol != "vela" || !core.ExplicitPlay(ctx) {
		return func() {}
	}
	started := time.Now()
	m.log.DebugContext(ctx, "Vela Play source selection stage started", "session", s.id, "stage", stage)
	return func() {
		elapsed := time.Since(started)
		if elapsed >= 250*time.Millisecond {
			m.log.InfoContext(ctx, "Vela Play source selection stage took longer than 250 ms",
				"session", s.id, "stage", stage, "elapsed_ms", elapsed.Milliseconds())
			m.recordTimelineContext(ctx, s, TimelineEvent{
				Kind: "vela_source_timing", Level: "info", Message: "Source check",
				Detail: stage + "|" + strconv.FormatInt(elapsed.Milliseconds(), 10),
			})
		}
	}
}
