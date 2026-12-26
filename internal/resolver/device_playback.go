package resolver

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"sort"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/trackprefs"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/vault"
)

type versionMenuKey struct{}

func forVersionMenu(ctx context.Context) context.Context {
	return context.WithValue(ctx, versionMenuKey{}, true)
}

// Soft source ranking considers decoder capabilities, not delivery policy.
// Owner quality rules and app bitrate presets are output targets: choosing a
// source that needs an encode for one of those targets is deliberate and must
// not change the established source ranking. When video cannot be encoded (or
// the caller explicitly requires copy), the complete effective caps apply.
func devicePlaybackCaps(caps core.ClientCaps, remoteCap int, requireCopy bool) (core.ClientCaps, int) {
	if requireCopy {
		return caps, remoteCap
	}
	return caps.SourceCompatibilityCaps(), 0
}

func releaseVideoPenalty(rel core.Release, title *core.Title, caps core.ClientCaps, remoteCap int, probe core.MediaInfo, probed bool) int {
	video, _, _ := releaseDevicePenalties(rel, title, caps, remoteCap, probe, probed, false, nil, nil)
	return video
}

// deviceHDRSourcePreference applies to Auto within the owner's quality and
// custom-format order. Prefer ranges that can survive playback on this device.
func deviceHDRSourcePreference(caps core.ClientCaps, p core.QualityProfile) bool {
	return !caps.NoDeviceFit && !caps.Download && caps.BroadcastBitrateKbps == 0 &&
		(caps.DolbyVision && p.AllowDolbyVision || caps.HDR10 && p.AllowHDR)
}

var (
	dolbyVisionTag            = regexp.MustCompile(`(?i)(^|[^a-z0-9])(?:dv|dovi|dolby[ ._-]*vision)(?:$|[^a-z0-9])`)
	hdrFallbackTag            = regexp.MustCompile(`(?i)(^|[^a-z0-9])(?:hdr10plus|hdr10|hdr|hybrid)(?:$|[^a-z0-9])`)
	dolbyVisionProfileFiveTag = regexp.MustCompile(`(?i)(^|[^a-z0-9])(?:dv|dovi|dolby[ ._-]*vision)[ ._-]*(?:profile[ ._-]*|p[ ._-]*)?5(?:$|[^a-z0-9])`)
)

func hasHybridDolbyVision(name string, probe core.MediaInfo, probed bool) bool {
	if probed {
		return transcode.HasHDR10Base(probe.Video(), core.ClientCaps{HDR10: true})
	}
	return dolbyVisionTag.MatchString(name) && hdrFallbackTag.MatchString(name) &&
		!dolbyVisionProfileFiveTag.MatchString(name)
}

func deviceRangeFit(rel core.Release, title *core.Title, caps core.ClientCaps, probe core.MediaInfo, probed bool, profile core.QualityProfile, hybrid bool) int {
	caps.DolbyVision = caps.DolbyVision && profile.AllowDolbyVision
	caps.HDR10 = caps.HDR10 && profile.AllowHDR
	if !probed && hybrid {
		rel.Info.DolbyVision, rel.Info.HDR10 = true, true
	}
	if !probed && !rel.Info.DolbyVision && !rel.Info.HDR10 {
		return 0
	}
	if !probed {
		probe = estimateVariantInfo(title, sizedForEpisode(rel), nil)
		if v := probe.Video(); v != nil && v.DolbyVision && dolbyVisionProfileFiveTag.MatchString(rel.Name) {
			v.DolbyVisionProfile, v.DolbyVisionCompatibilityID = 5, 0
		}
	}
	v := probe.Video()
	if v == nil {
		return 0
	}
	if releaseVideoPenalty(rel, title, caps, 0, probe, probed) != 0 {
		return 0
	}
	opts := core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}
	hdr10 := caps.HDR10 && (len(caps.HDRFormats) == 0 || slices.Contains(caps.HDRFormats, "hdr10"))
	hlg := caps.HDR10 && (len(caps.HDRFormats) == 0 || slices.Contains(caps.HDRFormats, "hlg"))
	if v.DolbyVision {
		if caps.DolbyVision && transcode.DirectPlayDolbyVisionRejection(v, caps, opts) == "" {
			return 2
		}
		if hdr10 && transcode.HasHDR10Base(v, caps) {
			return 1
		}
		return 0
	}
	if hdr10 && v.ColorTransfer == "smpte2084" || hlg && v.ColorTransfer == "arib-std-b67" {
		return 1
	}
	return 0
}

type audioFit uint8

const (
	audioUnknown audioFit = iota
	audioCopies
	audioConverts
)

func releaseDevicePenalties(rel core.Release, title *core.Title, caps core.ClientCaps, remoteCap int, probe core.MediaInfo, probed, weighAudio bool, wanted []string, playback *core.DecideOptions) (videoPenalty int, audio audioFit, native bool) {
	if caps.NoDeviceFit || caps.Download || caps.BroadcastBitrateKbps > 0 {
		return 0, audioUnknown, false
	}
	weighAudio = weighAudio && (len(caps.AudioCodecs) > 0 || len(caps.TranscodeAudioCodecs) > 0 || len(caps.AudioLimits) > 0 || caps.ConvertSurroundAudio)
	checkVideo := len(caps.VideoCodecs) > 0 || caps.MaxHeight > 0 || caps.MaxBitrateKbps > 0 ||
		len(caps.VideoMaxHeights) > 0 || len(caps.VideoMaxBitrates) > 0 || len(caps.VideoLevels) > 0 ||
		caps.Product != "" || caps.Platform != "" || caps.Protocol != "" || playback != nil
	if !checkVideo && !weighAudio {
		return 0, audioUnknown, false
	}
	info := probe
	estimated := !probed || probe.Estimated
	original := false
	if estimated {
		fit := releaseVideoFit(rel, title, caps, remoteCap)
		if checkVideo && fit.kind != videoCopy {
			videoPenalty = 2 + oversizedVideo(rel.Info.Height, caps.MaxHeight, int(fit.averageKbps), caps.MaxBitrateKbps)
		}
		// Missing video facts leave the release eligible for probing.
		checkVideo = checkVideo && videoPenalty == 0 && (rel.Info.VideoCodec != "" || rel.Info.DolbyVision || rel.Info.HDR10) &&
			(rel.Info.Container != "" || caps.Protocol == "vela" || playback != nil)
		if !checkVideo && (!weighAudio || rel.Info.AudioCodec == "") {
			return videoPenalty, audioUnknown, false
		}
		original = videoPenalty == 0 && caps.OriginalSourceVideoCandidate(rel.Info.Container, rel.Info.VideoCodec)
		info = estimateVariantInfo(title, sizedForEpisode(rel), wanted)
		if fit.averageKbps <= 0 {
			info.BitrateKbps = 0
			for i := range info.Streams {
				info.Streams[i].BitrateKbps = 0
			}
		}
		// Keep declared channel counts, but don't judge the decoder
		// against guessed sample rates or audio bitrates.
		for i := range info.Streams {
			if weighAudio && info.Streams[i].Type == "audio" {
				info.Streams[i].SampleRate = 0
				info.Streams[i].BitrateKbps = 0
			}
		}
	} else if v := info.Video(); v != nil {
		original = caps.OriginalSourceVideoCandidate(info.Container, v.Codec) && caps.OriginalPlayback.SupportsVideo(info)
	}
	opts := core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}
	if caps.Protocol == "stremio" {
		opts.Protocol = core.ProtocolHTTP
	}
	if playback != nil {
		opts = *playback
		// Stream indices are specific to a file. Use the candidate's
		// default or preferred audio track when comparing sources.
		opts.AudioStream, opts.SubtitleStream = -1, -1
	}
	var audioKnown bool
	var selectedAudio *core.StreamInfo
	if weighAudio {
		pos := trackprefs.DefaultAudio(info, wanted, titleOriginalLanguage(title))
		if pos >= 0 && info.Streams[pos].Codec != "" {
			a := &info.Streams[pos]
			selectedAudio = a
			opts.AudioStream = a.Index
			if estimated && rel.Info.Container == "" {
				if transcode.AudioNeedsConversion(*a, caps) {
					audio = audioConverts
				} else if caps.SupportsAudio(a.Codec) {
					audio = audioCopies
				}
			} else {
				audioKnown = true
			}
		}
	}
	if !checkVideo && !audioKnown {
		return videoPenalty, audio, false
	}
	if original && opts.DirectPlay {
		originalOpts := opts
		if caps.MaxHeight > 0 && (opts.MaxHeight == 0 || caps.MaxHeight < opts.MaxHeight) {
			originalOpts.MaxHeight = caps.MaxHeight
		}
		originalInfo := info
		if estimated {
			originalInfo.Container = rel.Info.Container
		}
		if len(transcode.OriginalPlaybackBudgetRejection(originalInfo, caps, originalOpts, remoteCap)) == 0 {
			if a := selectedAudio; a != nil {
				audio = audioConverts
				if caps.OriginalPlayback.SupportsAudio(a.Codec) {
					audio = audioCopies
				}
			}
			return 0, audio, caps.OriginalPlayback.Supports(info, opts.AudioStream)
		}
	}
	d := transcode.Decide(info, caps, opts, transcode.Policy{RemoteMaxBitrateKbps: remoteCap})
	if d.Kind == "" {
		if playback != nil && checkVideo && info.Video() != nil {
			videoPenalty = 2 + oversizedVideo(info.Video().Height, caps.MaxHeight, info.BitrateKbps, caps.MaxBitrateKbps)
		}
		return videoPenalty, audio, false
	}
	if audioKnown {
		audio = audioCopies
		if d.Kind != core.DecisionDirectPlay && !d.AudioCopy {
			audio = audioConverts
		}
	}
	if checkVideo && d.Kind != core.DecisionDirectPlay && d.EncodesVideo(info) {
		videoPenalty = 2 + oversizedVideo(info.Video().Height, caps.MaxHeight, info.BitrateKbps, caps.MaxBitrateKbps)
	}
	return videoPenalty, audio, d.Kind == core.DecisionDirectPlay
}

func oversizedVideo(height, maxHeight, bitrate, maxBitrate int) int {
	if (maxHeight > 0 && height >= 2*maxHeight) || (maxBitrate > 0 && bitrate >= 2*maxBitrate) {
		return 1
	}
	return 0
}

type autoVideoFit uint8

const (
	autoVideoUnranked autoVideoFit = iota
	autoVideoCopy
	autoVideoUnknown
	autoVideoEncode
)

func foregroundVideoCopy(ctx context.Context, req core.ResolveRequest, mode string) bool {
	if req.Client.NoDeviceFit || mode != "only" || !playbackSearch(ctx) || !core.IsAutoVersionSelector(req.Prefer) ||
		req.PreferredOnly || req.Client.Download || req.Client.BroadcastBitrateKbps > 0 ||
		core.DiscNavigation(ctx) || channelAvailabilityCheck(ctx) {
		return false
	}
	selection, ok := core.PlaybackSourceDecision(ctx)
	return !ok || ((selection.Options.DirectPlay || selection.Options.DirectStream) &&
		!(selection.Options.BurnSubtitles && selection.Options.SubtitleStream >= 0))
}

// rankAutoVideoCopy retains every eligible release for health and open
// failover. Within a compatibility tier the owner's ranking leads, with
// native playback breaking ties between comparable video-copy releases.
func rankAutoVideoCopy(cands []candidate) {
	if len(cands) < 2 || cands[0].autoVideo == autoVideoUnranked {
		return
	}
	slices.SortStableFunc(cands, func(a, b candidate) int {
		return cmp.Compare(a.autoVideo, b.autoVideo)
	})
	for start := 0; start < len(cands) && cands[start].autoVideo == autoVideoCopy; {
		lead := cands[start]
		end := start + 1
		for end < len(cands) && cands[end].autoVideo == autoVideoCopy &&
			cands[end].cf == lead.cf && cands[end].keys.sourceBand == lead.keys.sourceBand &&
			cands[end].keys.revision == lead.keys.revision && sameQuality(lead, cands[end]) {
			end++
		}
		slices.SortStableFunc(cands[start:end], func(a, b candidate) int {
			if a.nativePlayback == b.nativePlayback {
				return 0
			}
			if a.nativePlayback {
				return -1
			}
			return 1
		})
		start = end
	}
}

// rankDevicePlayback shifts an encode down the existing ranking by a bounded
// number of positions. Only keeps audio conversion behind copy candidates
// so it can still recover when the compatible releases fail health checks.
// Video keeps its existing copy filter, with exceptions for pins and menus.
// For mobile, soft copy preferences stay within the quality group and height.
func rankDevicePlayback(cands []candidate, mode, preferred string, menu bool, trace *Trace, preserveQuality bool) []candidate {
	if len(cands) == 0 || mode == "off" {
		return cands
	}
	if mode == "only" {
		hasVideoCopy := false
		for _, c := range cands {
			hasVideoCopy = hasVideoCopy || c.videoPenalty == 0
		}
		if hasVideoCopy && !menu {
			kept := cands[:0]
			for _, c := range cands {
				if c.rel.ID == preferred || c.localFirst || c.videoPenalty == 0 {
					kept = append(kept, c)
				} else if trace != nil {
					trace.Candidates[c.trace].Reason = "video encode skipped because a video-copy version exists"
				}
			}
			cands = kept
		}
	}
	weight := 3
	if mode == "strong" {
		weight = 10
	}
	// Keep the original order between language and release policy bands.
	for start := 0; start < len(cands); {
		end := start + 1
		for end < len(cands) && sameDevicePreferenceBand(cands[start], cands[end], mode == "only") {
			if preserveQuality && (cands[start].keys.position != cands[end].keys.position || cands[start].keys.height != cands[end].keys.height) {
				break
			}
			end++
		}
		group := cands[start:end]
		hasCopy, hasConversion := false, false
		for _, c := range group {
			hasCopy = hasCopy || c.audio == audioCopies
			hasConversion = hasConversion || c.audio == audioConverts
		}
		for i := range group {
			c := &group[i]
			if hasCopy && hasConversion && c.audio != audioCopies {
				// An unknown soundtrack is no evidence of a copyable alternative.
				c.audioPenalty = 2
			}
			penalty := c.videoPenalty + c.audioPenalty
			c.deviceRank = i + weight*penalty
			if mode == "only" && penalty > 0 {
				c.deviceRank += len(group)
				if c.videoPenalty > 0 {
					c.deviceRank += len(group)
				}
			}
		}
		if start == 0 && group[0].deviceRank == 0 && mode != "only" {
			break
		}
		sort.SliceStable(group, func(i, j int) bool { return group[i].deviceRank < group[j].deviceRank })
		start = end
	}
	return cands
}

// preferMobileAudioCopy is the foreground Auto tie-break. Preserve the
// ranked picture quality and the owner's release and language preferences.
func preferMobileAudioCopy(cands []candidate) {
	lead := cands[0]
	if lead.audio != audioConverts || lead.videoPenalty != 0 || lead.rel.Info.Height <= 0 {
		return
	}
	for i := 1; i < len(cands); i++ {
		c := cands[i]
		a, b := lead.rel.Info, c.rel.Info
		if !sameDevicePreferenceBand(lead, c, false) || !samePreferenceTier(lead, c) ||
			lead.keys.position != c.keys.position || lead.keys.height != c.keys.height ||
			lead.keys.revision != c.keys.revision || lead.cf != c.cf ||
			a.Height != b.Height || a.Source != b.Source || a.VideoCodec != b.VideoCodec ||
			a.HDR10 != b.HDR10 || a.DolbyVision != b.DolbyVision || a.Stereo3D != b.Stereo3D {
			return
		}
		if c.audio == audioCopies {
			copy(cands[1:i+1], cands[:i])
			cands[0] = c
			return
		}
	}
}

func sameDevicePreferenceBand(a, b candidate, only bool) bool {
	return a.preferredStereo == b.preferredStereo && a.localFirst == b.localFirst && a.identityWeak == b.identityWeak && a.audioUnverified == b.audioUnverified && a.audioEvidence == b.audioEvidence && a.trackPreference == b.trackPreference &&
		(only || a.policy.Fallback == b.policy.Fallback && a.langOK == b.langOK && a.bandwidth == b.bandwidth)
}

func (s *Service) autoVersionCandidates(caps core.ClientCaps, profile core.QualityProfile, candidates []candidate) []candidate {
	videoOff, _ := s.transcodeSettingsFor(caps)
	effective := releaseparse.EffectiveThreeDMode(profile.ThreeDMode, caps)
	var eligible []candidate
	for _, c := range candidates {
		if preferredStereo(c, profile, caps) ||
			(!releaseparse.IsStereo(c.rel.Info.Stereo3D) && effective != core.ThreeDRequire && (!videoOff || c.videoPenalty == 0)) {
			eligible = append(eligible, c)
		}
	}
	return eligible
}

func (s *Service) includeVideoCopyVersion(ctx context.Context, req core.ResolveRequest, candidates []candidate, versions []core.ReleaseVariant, wanted []string, limit int) []core.ReleaseVariant {
	videoOff, remoteCap := s.transcodeSettingsFor(req.Client)
	mode := s.resolverCfg().PreferDirectVersions
	caps, remoteCap := devicePlaybackCaps(req.Client, remoteCap, videoOff)
	if len(versions) == 0 || len(candidates) == 0 || req.Client.Download {
		return versions
	}
	isConcrete := func(v core.ReleaseVariant) bool {
		return v.Release.ID != "" && !core.IsAutoVersionSelector(v.Release.ID) && !core.IsExplicitVersionSlotSelector(v.Release.ID)
	}
	positional := positionalMenu(req)
	playable := func(v core.ReleaseVariant) bool {
		// A positional (Plex) menu decides from the release's descriptor:
		// a probe finishing must not add or remove a row.
		probed := !v.Info.Estimated && !positional
		return isConcrete(v) && releaseVideoPenalty(v.Release, req.Title, caps, remoteCap, v.Info, probed) == 0
	}
	hasCopy, hasEncode := false, false
	plays := make(map[string]bool, len(versions))
	for i := range versions {
		v := &versions[i]
		if !isConcrete(*v) {
			continue
		}
		if playable(*v) {
			hasCopy = true
			plays[v.ID] = true
		} else {
			hasEncode = true
			if videoOff {
				v.Availability = core.VersionUnavailable
				v.AvailabilityNote = "This device needs video transcoding to play this version."
			}
		}
	}
	if versions[0].FixedLabel {
		return versions
	}
	if !hasCopy {
		if limit <= 0 || limit > core.MaxVariants {
			limit = core.MaxVariants
		}
		for _, c := range candidates {
			if c.videoPenalty != 0 {
				continue
			}
			r := c.rel
			info, ok := s.probedMediaIn(ctx, r)
			if !ok {
				info = estimateVariantInfo(req.Title, sizedForEpisode(r), wanted)
			}
			availability, note := s.classifyVariantAvailability(ctx, req.Title.Key, r, false, true)
			v := core.ReleaseVariant{ID: r.ID, Release: r, Info: info, Edition: r.Info.Edition, Label: variantLabel(r, "alt"), Availability: availability, AvailabilityNote: note}
			plays[v.ID] = true
			if len(versions) < limit || len(versions) == 1 || positionalMenu(req) {
				// A positional (Plex) menu never trades a listed row away.
				versions = append(versions, v)
			} else {
				versions[len(versions)-1] = v
			}
			break
		}
	}
	if hasEncode && (videoOff || mode != "off") {
		// Auto keeps index zero. Playable explicit versions come first.
		explicit := versions[1:]
		sort.SliceStable(explicit, func(i, j int) bool { return plays[explicit[i].ID] && !plays[explicit[j].ID] })
	}
	return versions
}

// preferReadyVelaVideoCopy uses the device video penalty before attempting
// source opens. A compatible, ready release can avoid a video encode, but
// must still satisfy the owner's rules, language, edition and delivery fit.
// Keep the higher resolution when video conversion is available.
func (s *Service) preferReadyVelaVideoCopy(ctx context.Context, req core.ResolveRequest, cands []candidate, trace *Trace) bool {
	if len(cands) < 2 || cands[0].videoPenalty == 0 || req.Client.Protocol != "vela" ||
		s.resolverCfg().PreferDirectVersions == "off" || !playbackSearch(ctx) ||
		!core.IsAutoVersionSelector(req.Prefer) || req.PreferredOnly || req.Client.Download ||
		req.Client.BroadcastBitrateKbps > 0 || core.DiscNavigation(ctx) || channelAvailabilityCheck(ctx) ||
		req.PreferVideoCodec != "" || cands[0].keys.addonOrder > 0 {
		return false
	}
	if selection, ok := core.PlaybackSourceDecision(ctx); ok && (selection.Options.AudioStream >= 0 ||
		selection.Options.SubtitleStream >= 0 || !selection.Options.DirectPlay && !selection.Options.DirectStream) {
		return false
	}
	lead := cands[0]
	videoOff, _ := s.transcodeSettingsFor(req.Client)
	var ready []candidate
	var rest []candidate
	for _, c := range cands {
		if c.knownVideoCopy() && c.rel.Info.Edition == lead.rel.Info.Edition && c.bandwidth >= lead.bandwidth &&
			(c.rel.Info.ResolutionTier() >= 720 || c.rel.Info.ResolutionTier() == lead.rel.Info.ResolutionTier()) &&
			(videoOff || c.rel.Info.ResolutionTier() >= lead.rel.Info.ResolutionTier()) &&
			sameDevicePreferenceBand(c, lead, true) && c.policy.Fallback <= lead.policy.Fallback &&
			(!lead.localFirst || c.localFirst) &&
			c.keys.sourceBand <= lead.keys.sourceBand &&
			(!lead.langOK || c.langOK) && !c.identityConflict && !c.belowScore && !c.fallback && !c.starved &&
			c.keys.addonOrder == 0 && !c.rel.OpensOnDemand() && (c.localFirst || c.verified || s.candidateKnownCached(c) || vault.KeyOf(c.rel) != "") {
			ready = append(ready, c)
		} else {
			rest = append(rest, c)
		}
	}
	if len(ready) == 0 {
		return false
	}
	if trace != nil {
		trace.Candidates[ready[0].trace].DevicePreference = "device can play this version without a video encode"
	}
	copy(cands, ready)
	copy(cands[len(ready):], rest)
	return true
}
