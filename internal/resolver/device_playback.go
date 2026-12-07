package resolver

import (
	"context"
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
	video, _ := releaseDevicePenalties(rel, title, caps, remoteCap, probe, probed, false, nil)
	return video
}

// velaHDRSourcePreference applies to Auto within the owner's quality and
// custom-format order. Prefer ranges that can survive playback on this device.
func velaHDRSourcePreference(caps core.ClientCaps, p core.QualityProfile) bool {
	return caps.Protocol == "vela" && !caps.Download && caps.BroadcastBitrateKbps == 0 &&
		(caps.DolbyVision && p.AllowDolbyVision || caps.HDR10 && p.AllowHDR)
}

func velaRangeFit(rel core.Release, title *core.Title, caps core.ClientCaps, probe core.MediaInfo, probed bool, profile core.QualityProfile) int {
	caps.DolbyVision = caps.DolbyVision && profile.AllowDolbyVision
	caps.HDR10 = caps.HDR10 && profile.AllowHDR
	if !probed && !rel.Info.DolbyVision && !rel.Info.HDR10 {
		return 0
	}
	if !probed {
		probe = estimateVariantInfo(title, sizedForEpisode(rel), nil)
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

func releaseDevicePenalties(rel core.Release, title *core.Title, caps core.ClientCaps, remoteCap int, probe core.MediaInfo, probed, weighAudio bool, wanted []string) (videoPenalty int, audio audioFit) {
	if caps.Download || caps.BroadcastBitrateKbps > 0 {
		return 0, audioUnknown
	}
	weighAudio = weighAudio && (len(caps.AudioCodecs) > 0 || len(caps.TranscodeAudioCodecs) > 0 || len(caps.AudioLimits) > 0 || caps.ConvertSurroundAudio)
	checkVideo := len(caps.VideoCodecs) > 0 || caps.MaxHeight > 0 || caps.MaxBitrateKbps > 0 ||
		caps.Product != "" || caps.Platform != "" || caps.Protocol != ""
	if !checkVideo && !weighAudio {
		return 0, audioUnknown
	}
	info := probe
	estimated := !probed || probe.Estimated
	if estimated {
		if checkVideo && releaseNeedsVideoTranscode(rel, title, caps, remoteCap) {
			videoPenalty = 2 + oversizedVideo(rel.Info.Height, caps.MaxHeight, bitrateForRelease(rel, title), caps.MaxBitrateKbps)
		}
		// Missing video facts leave the release eligible for probing.
		checkVideo = checkVideo && videoPenalty == 0 && (rel.Info.VideoCodec != "" || rel.Info.DolbyVision || rel.Info.HDR10) &&
			(rel.Info.Container != "" || caps.Protocol == "vela")
		if !checkVideo && (!weighAudio || rel.Info.AudioCodec == "") {
			return videoPenalty, audioUnknown
		}
		info = estimateVariantInfo(title, sizedForEpisode(rel), wanted)
		if bitrateForRelease(rel, title) <= 0 {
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
	}
	opts := core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}
	if caps.Protocol == "stremio" {
		opts.Protocol = core.ProtocolHTTP
	}
	var audioKnown bool
	if weighAudio {
		pos := trackprefs.DefaultAudio(info, wanted, titleOriginalLanguage(title))
		if pos >= 0 && info.Streams[pos].Codec != "" {
			a := info.Streams[pos]
			opts.AudioStream = a.Index
			if estimated && rel.Info.Container == "" {
				if transcode.AudioNeedsConversion(a, caps) {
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
		return videoPenalty, audio
	}
	d := transcode.Decide(info, caps, opts, transcode.Policy{RemoteMaxBitrateKbps: remoteCap})
	if d.Kind == "" {
		return videoPenalty, audio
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
	return videoPenalty, audio
}

func bitrateForRelease(rel core.Release, title *core.Title) int {
	if title == nil || title.Runtime <= 0 || rel.Info.FullSeason {
		return 0
	}
	return int(float64(rel.Size) * 8 / title.Runtime.Seconds() / 1000)
}

func oversizedVideo(height, maxHeight, bitrate, maxBitrate int) int {
	if (maxHeight > 0 && height >= 2*maxHeight) || (maxBitrate > 0 && bitrate >= 2*maxBitrate) {
		return 1
	}
	return 0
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
				if c.rel.ID == preferred || c.videoPenalty == 0 {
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

func sameDevicePreferenceBand(a, b candidate, only bool) bool {
	return a.identityWeak == b.identityWeak && a.audioUnverified == b.audioUnverified && a.trackPreference == b.trackPreference &&
		(only || a.policy.Fallback == b.policy.Fallback && a.langOK == b.langOK && a.bandwidth == b.bandwidth)
}

func (s *Service) autoVersionCandidates(caps core.ClientCaps, candidates []candidate) []candidate {
	videoOff, _ := s.transcodeSettingsFor(caps)
	var eligible []candidate
	for _, c := range candidates {
		if !releaseparse.IsStereo(c.rel.Info.Stereo3D) && (!videoOff || c.videoPenalty == 0) {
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
	playable := func(v core.ReleaseVariant) bool {
		return isConcrete(v) && releaseVideoPenalty(v.Release, req.Title, caps, remoteCap, v.Info, !v.Info.Estimated) == 0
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
	if !hasCopy {
		if limit <= 0 || limit > core.MaxVariants {
			limit = core.MaxVariants
		}
		for _, c := range candidates {
			if c.videoPenalty != 0 {
				continue
			}
			r := c.rel
			info, ok := s.probedMediaFor(r)
			if !ok {
				info = estimateVariantInfo(req.Title, sizedForEpisode(r), wanted)
			}
			availability, note := s.classifyVariantAvailability(ctx, req.Title.Key, r, false, true)
			v := core.ReleaseVariant{ID: r.ID, Release: r, Info: info, Edition: r.Info.Edition, Label: variantLabel(r, "alt"), Availability: availability, AvailabilityNote: note}
			plays[v.ID] = true
			if len(versions) < limit || len(versions) == 1 {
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
			(c.rel.Info.Height >= 720 || c.rel.Info.Height == lead.rel.Info.Height) &&
			(videoOff || c.rel.Info.Height >= lead.rel.Info.Height) &&
			sameDevicePreferenceBand(c, lead, true) && c.policy.Fallback <= lead.policy.Fallback &&
			(!lead.localFirst || c.localFirst) && (!lead.subtitlePriority || c.subtitlePriority) &&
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
