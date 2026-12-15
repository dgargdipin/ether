package sessions

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// ProgressWriter persists the timeline after the caller has checked ownership.
type ProgressWriter interface {
	Progress(context.Context, int64, core.RatingKey, time.Duration, time.Duration, string) error
}

// RecordProgress preserves the existing treatment of extras, which do not
// enter the viewer's library watch history.
func RecordProgress(ctx context.Context, writer ProgressWriter, viewer int64, key core.RatingKey, position, duration time.Duration, state string) error {
	if writer == nil || key.Kind() == core.KindExtra {
		return nil
	}
	return writer.Progress(ctx, viewer, key, position, duration, state)
}

// Jellyfin and Emby can send a failed stop or a stop without a playhead. The
// stop still closes the source, but the last usable position belongs to the
// earlier progress report.
func mediaBrowserStopWithoutProgress(protocol frontend.Protocol, t frontend.Timeline) bool {
	return (protocol == "jellyfin" || protocol == "emby") && t.State == "stopped" && (t.SourceError || t.Position == 0)
}

// A start at zero confirms the player opened. Progress reports establish
// whether it played from the beginning or is still seeking to its resume point.
func mediaBrowserStartAtZero(protocol frontend.Protocol, t frontend.Timeline) bool {
	return (protocol == "jellyfin" || protocol == "emby") && t.Started && t.Position == 0
}
