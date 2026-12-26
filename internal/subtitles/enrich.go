package subtitles

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Enrich attaches the release's declared sidecars and cached provider tracks
// during playback preparation. The preparing generation owns the source
// during local hashing, so it cannot be disposed during failover.
func (s *Service) Enrich(ctx context.Context, title *core.Title, user *core.User, res *core.Resolution, src core.MediaSource, info *core.MediaInfo, prefs ...Preferences) {
	s.EnrichWithLocal(ctx, title, user, res, src, info, nil, firstPrefs(prefs))
}

// EnrichWithLocal merges sidecars beside the source with declared add-on
// tracks and cached selections valid for the opened release.
func (s *Service) EnrichWithLocal(ctx context.Context, title *core.Title, user *core.User, res *core.Resolution, src core.MediaSource, info *core.MediaInfo, local []core.StreamInfo, pref Preferences) {
	if info == nil || res == nil {
		return
	}
	if s != nil && s.addonSubtitleSealer != nil {
		local = append(local, addonSidecarCandidates(res.Release.AddonSubtitles)...)
	}
	release := res.Release.Name
	hash := ""
	if s != nil && s.Enabled() && src != nil && strings.HasPrefix(res.Release.ID, "local:") {
		var err error
		hash, err = MovieHash(src, src.Size())
		if err != nil {
			s.log.Debug("local subtitle hash unavailable", "error", err)
		} else if title != nil {
			s.RememberVideoHash(title.Key, release, hash, src.Size())
			if revision := core.SourceRevision(&core.PlaySession{Key: title.Key, Source: src}); revision != "" {
				s.RememberVideoHash(title.Key, revision, hash, src.Size())
			}
		}
		// NapiProjekt needs the first 10 MiB, read only from local files.
		if title != nil && s.NapiProjektEnabled() {
			if napi, err := NapiHash(src, src.Size()); err == nil {
				s.RememberNapiHash(title.Key, release, napi)
				if revision := core.SourceRevision(&core.PlaySession{Key: title.Key, Source: src}); revision != "" {
					s.RememberNapiHash(title.Key, revision, napi)
				}
			}
		}
	}
	sidecars, err := s.MergeReleaseSidecars(ctx, title, user, info.Streams, local, release, hash, pref)
	if err != nil {
		s.log.Debug("subtitle enrichment unavailable", "error", err)
	}
	info.Streams = append(info.Streams, sidecars...)
}
