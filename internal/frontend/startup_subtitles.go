package frontend

import (
	"context"
	"slices"
)

// StartupSubtitleReader offers the primary automatic sidecar during a
// foreground play response, within the session broker's startup budget.
type StartupSubtitleReader interface {
	PreferredSubtitleAtStart(ctx context.Context, access SessionAccess, sessionID, sourceRevision string) (StreamInfo, bool)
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
