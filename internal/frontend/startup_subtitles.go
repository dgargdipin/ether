package frontend

import (
	"context"
	"slices"
	"time"
)

// StartupSubtitleReader offers the primary automatic sidecar during a
// foreground play response, within the session broker's startup budget.
type StartupSubtitleReader interface {
	PreferredSubtitleAtStart(ctx context.Context, access SessionAccess, sessionID, sourceRevision string) (StreamInfo, bool)
}

// StartupSubtitleStarter begins the startup subtitle lookup right after Open,
// beside the stream start. It publishes nothing until the same request reaches
// PreferredSubtitleAtStart; if the request ends first, the work is abandoned.
type StartupSubtitleStarter interface {
	StartPreferredSubtitle(ctx context.Context, access SessionAccess, sessionID, sourceRevision string, requested time.Time) bool
}

// BeginStartupSubtitle starts AddStartupSubtitle's lookup early. Call it after
// Open only where the same request then calls AddStartupSubtitle (or stops the
// session) once the stream has started. requested is when the play request
// arrived, for timing logs only.
func BeginStartupSubtitle(ctx context.Context, sessions Sessions, access SessionAccess, sessionID string, plan *PlayPlan, requested time.Time) {
	starter, ok := sessions.(StartupSubtitleStarter)
	if !ok || plan.Media.Estimated || plan.Media.Video() == nil {
		return
	}
	starter.StartPreferredSubtitle(ctx, access, sessionID, plan.ETag, requested)
}

// AddStartupSubtitle refreshes the play response with an authorized sidecar.
// The stream decision still describes the video and its in-band tracks.
func AddStartupSubtitle(ctx context.Context, sessions Sessions, access SessionAccess, sessionID string, plan *PlayPlan) {
	reader, ok := sessions.(StartupSubtitleReader)
	if !ok || plan.Media.Estimated || plan.Media.Video() == nil {
		return
	}
	track, ok := reader.PreferredSubtitleAtStart(ctx, access, sessionID, plan.ETag)
	if !ok {
		return
	}
	plan.Media.Streams = slices.Clone(plan.Media.Streams)
	if i := slices.IndexFunc(plan.Media.Streams, func(st StreamInfo) bool { return st.Type == "subtitle" && st.Index == track.Index }); i >= 0 {
		plan.Media.Streams[i] = track
	} else {
		plan.Media.Streams = append(plan.Media.Streams, track)
	}
	if track.Default {
		plan.SelectedSubtitle = &track.Index
	}
}
