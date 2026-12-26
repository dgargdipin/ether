package resolver

import (
	"bytes"
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/vault"
)

const cachedCopyFitReason = "Reused the copy already playing/cached — fits your profile"

type playingCopyMediaKey struct{}
type cachedFitReadKey struct{}

func (s *Service) SetCachedCopyPlayback(
	playing func(core.RatingKey) []core.PlayingCopy,
	allowed func(context.Context, *core.User, *core.Title) bool,
	subtitles func(context.Context, *core.Title, *core.User, core.MediaInfo, core.Release) []core.StreamInfo,
	viewer func(context.Context, core.ResolveRequest) (*core.User, error),
) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.playingCopies, s.cachedCopyAllowed, s.cachedCopySubtitles = playing, allowed, subtitles
	s.cachedCopyViewer = viewer
}

type cachedCopyEvidence struct {
	release core.Release
	playing core.PlayingCopy
	state   core.ReleaseCacheState
	stored  core.Release
}

func (s *Service) resolveCachedCopyFit(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, readLocalFiles func(context.Context) []core.Release, trace *Trace) *core.Resolution {
	if !playbackSearch(ctx) || trace.Speculative || core.IsPlaybackProbe(ctx) || core.KeepWork(ctx) ||
		!core.IsAutoVersionSelector(req.Prefer) || req.PreferredOnly || req.PreferVideoCodec != "" ||
		req.Client.Download || req.Client.OriginalDownload || req.Client.BroadcastBitrateKbps > 0 ||
		core.DiscNavigation(ctx) || channelAvailabilityCheck(ctx) || usesPluginRanking(profile) {
		return nil
	}
	if req.Title.Type != core.TypeMovie && req.Title.Type != core.TypeEpisode {
		return nil
	}

	s.cfgMu.RLock()
	playing, allowed, sidecars, load, viewer := s.playingCopies, s.cachedCopyAllowed, s.cachedCopySubtitles, s.localCacheStates, s.cachedCopyViewer
	s.cfgMu.RUnlock()
	attempt, cancel := context.WithTimeout(core.WithLocalResponse(ctx), 350*time.Millisecond)
	defer cancel()
	attempt = context.WithValue(attempt, cachedFitReadKey{}, true)

	pool := make(map[string]cachedCopyEvidence)
	var ids []string
	add := func(r core.Release) {
		if r.ID == "" || pool[r.ID].release.ID != "" || r.OpensOnDemand() {
			return
		}
		ids = append(ids, r.ID)
		pool[r.ID] = cachedCopyEvidence{release: r}
	}
	media := make(map[string]core.MediaInfo)
	if playing != nil {
		for _, copy := range playing(req.Title.Key) {
			r := copy.Resolution.Release
			add(r)
			entry, ok := pool[r.ID]
			if !ok || copy.LastPlayed.Before(entry.playing.LastPlayed) {
				continue
			}
			entry.playing = copy
			pool[r.ID] = entry
			// Viewer-specific sidecars are added separately for this request.
			delete(media, r.ID)
			if !copy.Media.Estimated && copy.Media.Video() != nil {
				info := copy.Media
				info.Streams = slices.DeleteFunc(slices.Clone(info.Streams), func(stream core.StreamInfo) bool {
					return stream.External
				})
				media[r.ID] = info
			}
		}
	}
	attempt = context.WithValue(attempt, playingCopyMediaKey{}, media)
	s.mu.RLock()
	last := s.searchCache[searchCacheKey(search)]
	s.mu.RUnlock()
	if !last.forgotten && last.serves(search) {
		search = withSearchEnrichment(search, last.req)
		for _, r := range last.results {
			add(r)
		}
	}
	localFiles := readLocalFiles(attempt)
	grants := make(map[string]bool, len(localFiles))
	for _, r := range localFiles {
		add(r)
		grants[r.ID] = true
	}
	prepared := preparedAutoSource(ctx)
	if prepared != nil {
		add(prepared.Release)
		for _, r := range prepared.Alternates {
			add(r)
		}
	}
	if r, ok := s.playedReleaseForSlots(req); ok {
		add(r)
	}
	if load != nil {
		for _, r := range s.withVaultVersionSources(attempt, req.Title, nil) {
			add(r)
			entry := pool[r.ID]
			entry.stored = r
			pool[r.ID] = entry
		}
	}
	if search.Type == core.TypeEpisode {
		// Keep one row per targeted episode. The cache stores the selected
		// episode's ID even when the listing offered a whole pack.
		var targeted []string
		seen := make(map[string]bool, len(ids))
		for _, id := range ids {
			entry := pool[id]
			r := withTarget(entry.release, search)
			if !seen[r.ID] {
				targeted = append(targeted, r.ID)
				seen[r.ID] = true
			}
			if r.ID != id && pool[r.ID].release.ID == "" {
				entry.release = r
				pool[r.ID] = entry
			}
		}
		ids = targeted
	}
	if load != nil {
		var usenet []string
		for _, id := range ids {
			if pool[id].release.Protocol == core.ProtocolUsenet {
				usenet = append(usenet, id)
			}
		}
		for id, state := range load(attempt, usenet) {
			entry := pool[id]
			entry.state = state
			pool[id] = entry
		}
	}

	route, _ := ctx.Value(usenetRoutingKey{}).(*usenetRouting)
	ready := make(map[string]cachedCopyEvidence)
	var releases []core.Release
	now := s.now()
	for _, id := range ids {
		entry := pool[id]
		r, state := entry.release, entry.state
		if !route.allows(r) || r.GrantedLocalFile() && !grants[r.ID] {
			continue
		}
		releases = append(releases, r)
		if entry.playing.Resolution.Release.ID != "" || core.CacheComplete(state.Bytes, state.Size) ||
			(state.Bytes > 0 && !state.LastPlayed.IsZero() && now.Sub(state.LastPlayed) <= 30*24*time.Hour) ||
			r.GrantedLocalFile() || s.knownCached(r) {
			ready[id] = entry
		}
	}
	if len(ready) == 0 || attempt.Err() != nil {
		return nil
	}

	start := len(trace.Candidates)
	defer func() {
		// Only ready sources need fit diagnostics. On a miss, ordinary
		// discovery records the rest of the slate itself.
		trace.Candidates = append(trace.Candidates[:start], slices.DeleteFunc(trace.Candidates[start:], func(ct CandidateTrace) bool {
			return ct.CacheBlock == "" && !ct.Attempted
		})...)
	}()
	if allowed != nil && !allowed(attempt, req.User, req.Title) {
		for _, id := range ids {
			if entry, ok := ready[id]; ok {
				ct := pinCandidateTrace(entry.release)
				ct.Pinned, ct.CacheBlock = false, "access"
				trace.Candidates = append(trace.Candidates, ct)
			}
		}
		return nil
	}
	if viewer != nil {
		user, err := viewer(attempt, req)
		if err != nil {
			return nil
		}
		req.User = user
	}
	core.NotePrivate(ctx, releases)
	fitted, _, err := s.rankCandidatesWith(attempt, req, search, profile, releases, trace, "", rankEnv{cacheFit: true})
	if err != nil || attempt.Err() != nil {
		return nil
	}

	videoOff, remote := s.transcodeSettingsFor(req.Client)
	selection, hasSelection := core.PlaybackSourceDecision(ctx)
	heightCap := 0
	for _, h := range []int{req.Client.MaxHeight, req.Client.DeviceMaxHeight, req.Client.PreferredSourceHeight, selection.Options.MaxHeight} {
		if h > 0 && (heightCap == 0 || h < heightCap) {
			heightCap = h
		}
	}
	wanted := wantedAudio(profile, req.User, s.catalogLanguage())
	subs := wantedSubtitles(req.User)
	target, tracks := 0, 0
	preferredStereo := false
	for _, c := range fitted {
		h := c.rel.Info.Height
		if h <= 0 || heightCap > 0 && h > heightCap || !c.langOK && !c.audioUnverified || s.cachedFitProfileBlock(req, profile, c) != "" {
			continue
		}
		if h > target {
			target, tracks, preferredStereo = h, 0, false
		}
		if h == target {
			tracks = max(tracks, c.trackPreference)
			preferredStereo = preferredStereo || c.preferredStereo
		}
	}

	var fits []candidate
	for _, c := range fitted {
		if _, ok := ready[c.rel.ID]; !ok {
			continue
		}
		info := c.media
		if info.SyntheticBitrate {
			info.BitrateKbps = 0
			info.Size = max(info.FileSize, info.Size)
		}
		// An explicit stream index only describes the file it was issued for.
		streamScoped := hasSelection && (selection.Options.AudioStream >= 0 || selection.Options.SubtitleStream >= 0)
		block := ""
		switch {
		case target == 0 || c.rel.Info.Height != target:
			block = "height"
		case !c.videoProbed || info.Video().Codec == "" || c.sizeFit < 0 || videoOff && c.videoPenalty > 0:
			block = "device"
		case streamScoped && !preparedMatchesRelease(prepared, c.rel):
			block = "tracks"
		default:
			limit := transcode.SourceBitrateLimit(info, req.Client, selection.Options, remote)
			if limit.RejectsOriginal || limit.Kbps > 0 && (transcode.SourceBitrateKbps(info) <= 0 ||
				info.SyntheticBitrate && (info.Duration <= 0 || info.DurationEstimated || info.Size <= 0 && info.FileSize <= 0)) {
				block = "bitrate"
			} else if c.audioEvidence < core.AudioUnknown || !c.langOK && !c.audioUnverified ||
				!cachedAudioFits(c.rel, info, wanted) || tracks > c.trackPreference && len(releasepolicy.ProbedAudioLanguages(info.Streams)) > 0 ||
				core.PlaybackAudioSearch(ctx).PrefersVerifiedAudio() && c.audioEvidence != core.AudioConfirmed {
				block = "audioLanguage"
			} else {
				if sidecars != nil && len(subs) > 0 && !releaseHasWantedSubtitles(c.rel, info, true, subs) {
					info.Streams = sidecars(attempt, req.Title, req.User, info, c.rel)
				}
				switch {
				case len(subs) > 0 && !releaseHasWantedSubtitles(c.rel, info, true, subs):
					block = "subtitles"
				case prepared != nil && !core.SameReleaseCut(c.rel.Info, prepared.Release.Info):
					block = "edition"
				case preferredStereo && !c.preferredStereo:
					block = "device"
				default:
					block = s.cachedFitProfileBlock(req, profile, c)
				}
			}
		}
		if block == "" {
			opts := selection.Options
			if !hasSelection {
				opts = core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}
			}
			d := transcode.Decide(info, req.Client, opts, transcode.Policy{RemoteMaxBitrateKbps: remote})
			if selection.Decide != nil {
				d = selection.Decide(info, &core.Resolution{Release: c.rel, Title: req.Title.Key})
			}
			if d.Kind == "" || (videoOff || opts.DisableVideoTranscode || core.ClientConversionDisabled(ctx)) && d.EncodesVideo(info) {
				block = "device"
			}
		}
		if block != "" {
			noteCacheBlock(trace, c, block)
			continue
		}
		fits = append(fits, c)
	}
	for i := start; i < len(trace.Candidates); i++ {
		ct := &trace.Candidates[i]
		if _, ok := ready[ct.ReleaseID]; ok && ct.Rejected && ct.CacheBlock == "" {
			ct.CacheBlock = cacheFitRejection(ct.Reason)
		}
	}

	slices.SortStableFunc(fits, func(a, b candidate) int {
		x, y := ready[a.rel.ID], ready[b.rel.ID]
		return cmp.Or(cmp.Compare(y.state.Bytes, x.state.Bytes), cacheCopyLastPlayed(y).Compare(cacheCopyLastPlayed(x)), cmp.Compare(a.rel.ID, b.rel.ID))
	})
	for _, c := range fits {
		if attempt.Err() != nil {
			return nil
		}
		entry := ready[c.rel.ID]
		copy := &entry.playing.Resolution
		if !preparedMatchesRelease(copy, c.rel) {
			copy = prepared
		}
		var payload []byte
		if preparedMatchesRelease(copy, c.rel) && s.cachedFitPayloadValid(attempt, req.Title.Key, c.rel, copy.NZB) {
			payload = bytes.Clone(copy.NZB)
		} else {
			fetch := c.rel
			if key := vault.KeyOf(entry.stored); key != "" {
				// Keep original release facts for scoring and replay, but
				// use the vault descriptor without a fresh indexer grab.
				fetch.IndexerID, fetch.GUID = entry.stored.IndexerID, entry.stored.GUID
			}
			var data []byte
			switch {
			case c.rel.Protocol == core.ProtocolTorrent:
				if reader, ok := s.indexer.(interface {
					CachedPlaybackPayload(context.Context, core.Release) []byte
				}); ok {
					data = reader.CachedPlaybackPayload(attempt, c.rel)
				}
			case vault.KeyOf(fetch) != "" || c.rel.GrantedLocalFile():
				data, _ = s.fetchPlaybackCandidate(core.WithoutOnDemandStreams(attempt), fetch)
			}
			if s.cachedFitPayloadValid(attempt, req.Title.Key, c.rel, data) {
				payload = data
			}
		}
		if len(payload) == 0 || attempt.Err() != nil {
			noteCacheBlock(trace, c, "source")
			continue
		}
		ct := &trace.Candidates[c.trace]
		ct.Attempted, ct.Healthy, ct.HealthChecked = true, true, c.verified
		trace.Winner, trace.PlaybackReason = c.rel.ID, cachedCopyFitReason
		res := s.resolution(req.Title.Key, []candidate{c}, 0, payload, trace)
		trace.PlaybackReason, res.SelectionDetail = cachedCopyFitReason, cachedCopyFitReason
		return res
	}
	return nil
}

func cacheCopyLastPlayed(c cachedCopyEvidence) time.Time {
	if c.playing.LastPlayed.After(c.state.LastPlayed) {
		return c.playing.LastPlayed
	}
	return c.state.LastPlayed
}

func (s *Service) cachedFitPayloadValid(ctx context.Context, key core.RatingKey, rel core.Release, data []byte) bool {
	if debrid.IsPayload(data) {
		p, err := debrid.DecodePayload(data)
		if err != nil || p.URL == "" && (!p.IsDirect() || p.Link == "") || !p.Expires.IsZero() && !s.now().Before(p.Expires) {
			return false
		}
	}
	return s.preparedReadyValid(ctx, key, rel, data)
}

func (s *Service) cachedFitProfileBlock(req core.ResolveRequest, profile core.QualityProfile, c candidate) string {
	switch {
	case c.identityWeak || c.identityConflict:
		return "title"
	case c.belowScore:
		return "score"
	case c.fallback:
		return "quality"
	case c.policy.Fallback != 0 || c.keys.addonOrder != 0:
		return "profile"
	case s.recentlyFailedRelease(c.rel) || s.isBadRelease(c.rel) || s.rejectedFor(req.Title.Key, c.rel) ||
		s.recentlyFailedForTitle(req.Title.Key, c.rel) || s.recentlyUncachedTorrent(c.rel):
		return "source"
	}
	for _, rule := range profile.ReleaseRules {
		if !rule.Disabled && rule.Action == "prefer" &&
			slices.ContainsFunc(rule.Conditions, func(c core.ReleaseCondition) bool { return c.Field == "edition" }) &&
			c.policy.PreferRule(rule.ID) == 0 {
			return "edition"
		}
	}
	return ""
}

func cachedAudioFits(rel core.Release, info core.MediaInfo, wanted []string) bool {
	langs := releasepolicy.ProbedAudioLanguages(info.Streams)
	if len(langs) == 0 {
		langs = slices.DeleteFunc(slices.Clone(rel.Info.Languages), func(lang string) bool {
			return lang == releaseparse.LanguageMulti || lang == releaseparse.LanguageDual
		})
	}
	if len(langs) == 0 || len(wanted) == 0 {
		return true
	}
	return slices.ContainsFunc(langs, func(have string) bool {
		return slices.ContainsFunc(wanted, func(want string) bool {
			return releaseparse.LanguageMatch(have, want) != releaseparse.LanguageNoMatch
		})
	})
}

func cacheFitRejection(reason string) string {
	switch reason {
	case "source recently failed health check; retrying later", "source cannot serve this title":
		return "source"
	case ReasonAboveClientMaxResolution, ReasonAboveProfileMaxResolution, ReasonBelowProfileMinResolution:
		return "height"
	case reasonDolbyVision, reasonHDR, ReasonNeedsVideoTranscode, "video codec unsupported by client":
		return "device"
	}
	switch {
	case strings.HasPrefix(reason, "title mismatch"), strings.HasPrefix(reason, "episode title mismatch"):
		return "title"
	case strings.HasPrefix(reason, "audio language"):
		return "audioLanguage"
	case strings.HasPrefix(reason, "blocked custom format"):
		return "score"
	default:
		return "profile"
	}
}
