package plex

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Server) projectSourceTrackRow(ctx context.Context, pr *Request, title *frontend.Title, media frontend.MediaInfo, release frontend.Release, ps *frontend.PlaySession, sel selection, manualSubtitle bool) (frontend.MediaInfo, selection) {
	if pr == nil || pr.User == nil || s.svc().subtitles == nil || media.Estimated || media.ExternalProbe || media.StreamListIncomplete {
		return media, sel
	}
	var revision string
	var playID string
	var opened time.Time
	if ps != nil {
		revision = frontend.PlaybackSourceRevision(ps)
		playID = ps.ID
		opened = ps.StartedAt
	} else if source, ok := s.playback().(frontend.WarmSourceTrackReader); ok {
		if warm, when, found := source.WarmSourceTrackFacts(ctx, pr.User, s.clientCapsForKey(pr, title.Key), title.Key); found {
			if release.ID == warm.ID || release.ID == "" || strings.HasPrefix(release.ID, frontend.VersionSelectorPrefix) {
				if release.ID == "" || strings.HasPrefix(release.ID, frontend.VersionSelectorPrefix) {
					release = warm
				}
				opened = when
			}
		}
	}
	var requested time.Time
	if pr.versionFlowKey == title.Key {
		requested = pr.sourceTrackRequestAt
	}
	// An existing complete probe needs no added allowance after opening.
	if opened.IsZero() {
		opened = requested
	}
	return s.projectPreparedPlexTracks(ctx, pr, title, media, release, revision, playID, requested, opened, sel, manualSubtitle, pr.sourceTrackSubtitles)
}

func (s *Server) projectPreparedPlexTracks(ctx context.Context, pr *Request, title *frontend.Title, media frontend.MediaInfo, release frontend.Release, revision, playID string, requested, opened time.Time, sel selection, manual bool, subtitles string) (frontend.MediaInfo, selection) {
	access := s.plexStreamAccess(pr.User)
	access.Device.ID, access.Item = pr.ClientID, title.Key
	// The provider track remains an external text file. Only dialects with
	// known sidecar support may receive an automatic selection.
	selectSidecar := subtitles != "burn" && (subtitles == "sidecar" || browserClient(pr) || plexMobileOrTVBedrockClient(pr) || plexFireTV(pr))
	info := frontend.ProjectSourceTracks(ctx, s.svc().subtitles, frontend.SourceTrackRequest{
		Access: access, Title: title, Media: media, ReleaseID: release.ID, ReleaseName: release.Name, SourceRevision: revision, PlayID: playID,
		RequestedAt: requested, SourceOpenedAt: opened, ManualSubtitle: manual, SuppressAutomaticSelection: !selectSidecar,
	})
	rejectedPrepared := false
	if sel.subtitleSet && sel.subtitle >= 0 && sel.subtitle < len(media.Streams) && media.Streams[sel.subtitle].Type == "subtitle" {
		prior := media.Streams[sel.subtitle]
		pos := resolveSubtitle(&prior, sel.subtitle, info)
		if prior.External && prior.ExternalURL != "" {
			pos = -1
			for i, track := range info.Streams {
				if track.ExternalURL == prior.ExternalURL || track.PreparedSubtitleCacheURL == prior.ExternalURL {
					pos = i
					break
				}
			}
		}
		rejectedPrepared = !manual && frontend.IsPreparedSourceTrack(prior.ExternalURL) && (pos < 0 || !info.Streams[pos].Default)
		if pos < 0 && !rejectedPrepared {
			return media, sel
		}
		if pos >= 0 {
			sel.subtitle, sel.subtitleStream = pos, &info.Streams[pos]
		}
	}
	if !manual && selectSidecar {
		for pos := range info.Streams {
			track := &info.Streams[pos]
			if track.Default && frontend.IsPreparedSourceTrack(track.ExternalURL) {
				for i := range info.Streams {
					if info.Streams[i].Type == "subtitle" {
						info.Streams[i].Default = i == pos
					}
				}
				sel.subtitle, sel.subtitleSet, sel.subtitleStream = pos, true, track
				return info, sel
			}
		}
	}
	if rejectedPrepared {
		// An offered track that cannot be selected must not carry over
		// from the previous play. Run the ordinary preference fallback
		// against the real embedded tracks and existing sidecars.
		eligible := info
		eligible.Streams = slices.DeleteFunc(slices.Clone(info.Streams), func(track frontend.StreamInfo) bool {
			return frontend.IsPreparedSourceTrack(track.ExternalURL)
		})
		fallback := s.preferredSelection(ctx, pr.User, title.Key, eligible, title.Language, selection{})
		sel.subtitle, sel.subtitleSet, sel.subtitleStream = -1, fallback.subtitleSet, nil
		if fallback.subtitleSet && fallback.subtitle >= 0 && fallback.subtitle < len(eligible.Streams) {
			track := eligible.Streams[fallback.subtitle]
			if pos := resolveSubtitle(&track, fallback.subtitle, info); pos >= 0 {
				sel.subtitle, sel.subtitleStream = pos, &info.Streams[pos]
			}
		}
	}
	return info, sel
}
