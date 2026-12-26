package vela

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// AttachedSubtitleReader calls publish synchronously under the live session
// and source fences, with eligible sidecars and their assigned source indexes.
type AttachedSubtitleReader func(ctx context.Context, access frontend.SessionAccess, id string, item frontend.RatingKey, revision string, known []frontend.StreamInfo, publish func(string, []frontend.StreamInfo))

func (i *instance) refreshAttachedSubtitles(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, id string, s *playSession) {
	grants, ok := i.host.Identity.(frontend.GrantScopes)
	if i.attachedSubtitles == nil || !ok || viewer == nil || device.ID == "" {
		return
	}
	s.mu.Lock()
	paths, _ := s.plan["paths"].([]object)
	path := selectedPlaybackPath(s.plan, paths)
	revision, _ := path["sourceId"].(string)
	if revision == "" || s.viewer != viewer.ID || s.device != device.ID || s.item == 0 || s.channelID != "" ||
		!s.ended.IsZero() || s.stopping || s.commandActive || s.plan["purpose"] == "preview" || s.plan["extraId"] != nil {
		s.mu.Unlock()
		return
	}
	item, scope, source, seek, pathID := s.item, s.scope, s.source, s.seek, s.plan["selectedPathId"]
	known, c, original := s.media.Streams, s.client, s.client.usesEmbeddedSubtitles(path)
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "vela"}
	i.attachedSubtitles(ctx, access, id, item, revision, known, func(liveRevision string, tracks []frontend.StreamInfo) {
		if ctx.Err() != nil || liveRevision != revision || len(tracks) == 0 {
			return
		}
		current, err := grants.GrantScopeCurrent(ctx, scope, device)
		if err != nil || current == nil || current.ID != viewer.ID {
			return
		}
		// Resolve delivery for the incoming sidecars only. Existing track
		// delivery, including the selected track or Off, stays as it was.
		_, offered, _, _ := i.playbackTracks(ctx, access, id, frontend.MediaInfo{Streams: tracks}, frontend.Decision{}, -1, original, c, false)
		if len(offered) == 0 {
			return
		}

		i.mu.Lock()
		if i.sessions[id] != s {
			i.mu.Unlock()
			return
		}
		s.mu.Lock()
		i.mu.Unlock()
		defer s.mu.Unlock()
		paths, _ := s.plan["paths"].([]object)
		if ctx.Err() != nil || !s.ended.IsZero() || s.stopping || s.commandActive || s.source != source || s.seek != seek ||
			s.plan["selectedPathId"] != pathID || selectedPlaybackPath(s.plan, paths)["sourceId"] != revision {
			return
		}

		menu, _ := s.plan["subtitleTracks"].([]object)
		var added []frontend.StreamInfo
		for _, track := range offered {
			index := track["streamIndex"].(int)
			if slices.ContainsFunc(s.media.Streams, func(st frontend.StreamInfo) bool { return st.Index == index }) ||
				slices.ContainsFunc(menu, func(st object) bool { return st["id"] == track["id"] }) {
				continue
			}
			// playbackTracks only offers streams from the supplied slice.
			st := tracks[slices.IndexFunc(tracks, func(st frontend.StreamInfo) bool { return st.Index == index })]
			added = append(added, st)
			menu = append(menu, track)
		}
		if len(added) > 0 {
			s.media.Streams = append(slices.Clone(s.media.Streams), added...)
			s.plan["subtitleTracks"] = menu
			s.publish("plan")
		}
	})
}

func (s *playSession) fullTextSidecar(index int, delivery object) bool {
	return delivery["kind"] == "external" && delivery["format"] == "webvtt" &&
		slices.ContainsFunc(s.media.Streams, func(st frontend.StreamInfo) bool {
			return st.Index == index && st.Type == "subtitle" && st.External
		})
}
