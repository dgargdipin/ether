package plex

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	clientcaps "github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type deviceMediaRule struct{ container, video, audio, subtitle, protocol, context string }
type deviceLimit struct {
	scope, codec, field, comparison, value string
	list, encodeOnly                       bool
}
type devicePlaybackRule struct {
	selectAudio, selectedAudioOnly bool
	implicitAlternateAudio         bool
	refuseConversion               bool
	direct, output                 []deviceMediaRule
	limits                         []deviceLimit
}
type deviceProfileResult struct {
	reason string
	target *deviceMediaRule
}

// sourceDirectPlay checks the same profile as admission using media facts only.
// Estimates may rule out a known codec or container. The actual probe decides
// track compatibility and the profile's stream limits.
func (rule devicePlaybackRule) sourceDirectPlay(info frontend.MediaInfo, caps frontend.ClientCaps, opts frontend.DecideOptions) (string, bool) {
	v := info.Video()
	if v == nil || v.Codec == "" || info.Container == "" {
		return "", false
	}
	if !opts.DirectPlay {
		return textDirectPlayDisable, true
	}
	videoKbps := v.BitrateKbps
	if videoKbps <= 0 {
		videoKbps = info.BitrateKbps
	}
	if (caps.MaxBitrateKbps > 0 && info.BitrateKbps > caps.MaxBitrateKbps) ||
		(caps.VideoMaxBitrates[v.Codec] > 0 && videoKbps > caps.VideoMaxBitrates[v.Codec]) ||
		(caps.ExplicitMaxHeight && caps.MaxHeight > 0 && v.Height > caps.MaxHeight) ||
		(caps.VideoMaxHeights[v.Codec] > 0 && v.Height > caps.VideoMaxHeights[v.Codec]) {
		return "source exceeds the requested picture or bitrate limit", true
	}
	if info.Estimated {
		rule.limits = nil
	}
	if caps.ConvertSurroundAudio {
		rule.direct = slices.Clone(rule.direct)
		for i := range rule.direct {
			rule.direct[i].audio = strings.Join(frontend.FilterOutSurroundAudio(splitList(rule.direct[i].audio)), ",")
		}
	}
	m := buildMedia(&frontend.Title{}, info, 0)
	part := &m.Part[0]
	for i, st := range info.Streams {
		if (info.Estimated && st.Type != "video") || (st.Type == "subtitle" && st.Index != opts.SubtitleStream) {
			continue
		}
		stream := model.Stream{ID: int64(i + 1), Index: model.Ptr(st.Index), Codec: plexCodec(st.Codec), Bitrate: st.BitrateKbps}
		switch st.Type {
		case "video":
			stream.StreamType, stream.Width, stream.Height = 1, st.Width, st.Height
			stream.BitDepth, stream.Level, stream.DOVIProfile = st.BitDepth, max(0, st.Level), st.DolbyVisionProfile
			stream.FrameRate, stream.Profile = math.Round(st.FrameRate*1000)/1000, plexVideoProfile(st.Profile)
			if st.FieldOrder != "" && st.FieldOrder != "unknown" {
				stream.ScanType = "progressive"
				if st.Interlaced {
					stream.ScanType = "interlaced"
				}
			}
			if n, d, ok := plexSAR(st.SampleAspectRatio); ok && n != d {
				stream.Anamorphic = model.Ptr(max(n-d, d-n)*20 > d)
			}
		case "audio":
			stream.StreamType, stream.Channels, stream.SamplingRate = 2, st.Channels, st.SampleRate
			stream.LanguageCode = cmp.Or(frontend.DescribeTrack(st).Language(), st.Language, st.ImplicitLanguage)
			if st.Profile != "" || st.SampleFormat != "" {
				stream.Profile = audioProfile(&st)
			}
		case "subtitle":
			stream.StreamType = 3
			if st.External {
				stream.Index, stream.Selected = nil, model.Ptr(true)
			}
		default:
			continue
		}
		part.Stream = append(part.Stream, stream)
	}
	return rule.directReason(m, opts.AudioStream, opts.SubtitleStream, opts.AudioStream >= 0, caps), true
}

func profileContains(list, value string) bool {
	for _, v := range strings.Split(list, ",") {
		if v == "*" || strings.EqualFold(v, value) || (frontend.IsEAC3(value) && frontend.IsEAC3(v)) {
			return true
		}
	}
	return false
}

func (rule devicePlaybackRule) directReason(media model.Media, audio, subtitle int, explicitAudio bool, caps frontend.ClientCaps) string {
	if len(media.Part) == 0 {
		return "App cannot direct play this item."
	}
	part := media.Part[0]
	var video *model.Stream
	var audios, subs []model.Stream
	for _, s := range part.Stream {
		switch s.StreamType {
		case 1:
			if video == nil {
				v := s
				video = &v
			}
		case 2:
			audios = append(audios, s)
		case 3:
			subs = append(subs, s)
		}
	}
	if video == nil {
		return "App cannot direct play this item."
	}
	slices.SortFunc(audios, func(a, b model.Stream) int {
		if a.Index == nil || b.Index == nil {
			return 0
		}
		return *a.Index - *b.Index
	})
	ai := 0
	for i, s := range audios {
		if s.Index != nil && *s.Index == audio {
			ai = i
		}
	}
	noAudioLanguage := true
	for _, a := range audios {
		if a.LanguageCode != "" || a.Language != "" {
			noAudioLanguage = false
		}
	}
	if !explicitAudio && noAudioLanguage && rule.selectedAudioOnly {
		for i, a := range audios {
			if a.Channels > audios[ai].Channels {
				ai = i
			}
		}
	}
	var selectedAudio *model.Stream
	if len(audios) > 0 {
		selectedAudio = &audios[ai]
	}
	si := -1
	for i, s := range subs {
		if s.Index != nil && *s.Index == subtitle || s.Index == nil && s.Selected != nil && *s.Selected {
			si = i
		}
	}
	if !rule.selectAudio && len(audios) > 1 && ai > 0 {
		return "App cannot direct play this item. Selected audio stream is not the first audio stream and app cannot select audio streams in direct play."
	}

	if !rule.selectAudio && rule.implicitAlternateAudio && len(audios) > 1 && !explicitAudio {
		noLanguage := true
		for _, a := range audios {
			if a.LanguageCode != "" || a.Language != "" {
				noLanguage = false
			}
		}
		if noLanguage {
			return "App cannot direct play this item. Selected audio stream is not the first audio stream and app cannot select audio streams in direct play."
		}
	}
	owner := caps.OwnerPlayback
	var matches []deviceMediaRule
	for _, r := range rule.direct {
		containerOK := profileContains(r.container, media.Container)
		if owner.Containers {
			containerOK = caps.SupportsContainer(media.Container)
		}
		videoOK := profileContains(r.video, video.Codec)
		if owner.Video {
			videoOK = caps.SupportsVideo(normalizeCodec(video.Codec))
		}
		if (r.protocol == "" || r.protocol == "http") && containerOK && videoOK {
			matches = append(matches, r)
		}
	}
	if len(matches) == 0 {
		return fmt.Sprintf("App cannot direct play this item. No direct play video profile exists for protocol http, with container %s, and video codec %s.", media.Container, video.Codec)
	}
	hasSubtitleRenderer := false
	for _, r := range append(append([]deviceMediaRule(nil), rule.direct...), rule.output...) {
		if r.context == "subtitle" {
			hasSubtitleRenderer = true
		}
	}
	if si >= 0 && subs[si].Index == nil && !hasSubtitleRenderer && !owner.Subtitles {
		selectedCompatible := rule.selectedAudioOnly
		if selectedAudio != nil {
			for _, r := range matches {
				selectedCompatible = selectedCompatible || profileContains(r.audio, selectedAudio.Codec)
			}
		}
		if selectedCompatible {
			return "App cannot direct play this item. Selected sidecar subtitle stream cannot be direct played."
		}
	}
	var audioMatches []deviceMediaRule
	for _, r := range matches {
		compatible := true
		for _, a := range audios {
			if rule.selectedAudioOnly && selectedAudio != nil && a.ID != selectedAudio.ID {
				continue
			}
			if !profileContains(r.audio, a.Codec) && !owner.SupportsAudio(a.Codec) {
				compatible = false
				break
			}
		}
		if compatible {
			audioMatches = append(audioMatches, r)
		}
	}
	if len(audioMatches) == 0 {
		codec := "none"
		for _, a := range audios {
			if rule.selectedAudioOnly && selectedAudio != nil && a.ID != selectedAudio.ID {
				continue
			}
			found := owner.SupportsAudio(a.Codec)
			for _, r := range matches {
				found = found || profileContains(r.audio, a.Codec)
			}
			if !found {
				codec = a.Codec
				break
			}
		}
		return fmt.Sprintf("App cannot direct play this item. No direct play video profile exists for protocol http, with container %s, video codec %s, and audio codec %s.", media.Container, video.Codec, codec)
	}
	subtitleCodec := "none"
	if si >= 0 {
		subtitleCodec = subs[si].Codec
	}
	subtitleAllowed := hasSubtitleRenderer && si >= 0 && subs[si].Index == nil
	for _, r := range rule.output {
		if r.context == "subtitle" && si >= 0 && (frontend.IsTextSubtitle(subs[si].Codec) || subs[si].Codec == "none") {
			subtitleAllowed = true
		}
	}
	for _, r := range rule.direct {
		if r.context == "subtitle" && si >= 0 && frontend.IsTextSubtitle(subs[si].Codec) {
			subtitleAllowed = true
		}
	}
	for _, r := range audioMatches {
		if si < 0 || profileContains(r.subtitle, subtitleCodec) {
			subtitleAllowed = true
			break
		}
	}
	if si >= 0 && owner.Subtitles {
		subtitleAllowed = slices.Contains(caps.SubtitleCodecs, normalizeCodec(subtitleCodec)) ||
			slices.ContainsFunc(caps.SubtitleCodecs, func(codec string) bool { return plexCodec(codec) == subtitleCodec })
	}
	if !subtitleAllowed {
		audioCodec := "none"
		if selectedAudio != nil {
			audioCodec = selectedAudio.Codec
		}
		return fmt.Sprintf("App cannot direct play this item. No direct play video profile exists for protocol http, with container %s, using video codec %s, audio codec %s, and subtitle codec %s.", media.Container, video.Codec, audioCodec, subtitleCodec)
	}
	if si > 0 && !rule.selectAudio {
		return "App cannot direct play this item. Selected embedded subtitle stream is not the first embedded subtitle stream."
	}
	// Container constraints precede named-codec constraints, then wildcards.
	// A named-codec limitation overrides a wildcard default for the same field.
	for _, scope := range []string{"part", "video", "audio"} {
		namedFields := map[string]bool{}
		for _, wildcard := range []bool{false, true} {
			for _, l := range rule.limits {
				if l.encodeOnly || l.scope != scope || (l.codec == "*") != wildcard {
					continue
				}
				if wildcard && namedFields[l.field] {
					continue
				}
				codec := media.Container
				if scope == "video" {
					codec = video.Codec
				}
				if scope == "audio" {
					if selectedAudio == nil {
						continue
					}
					codec = selectedAudio.Codec
				}
				if !profileContains(l.codec, codec) || ownerOverridesDeviceLimit(caps, l, selectedAudio) {
					continue
				}
				if !wildcard {
					namedFields[l.field] = true
				}
				value := deviceLimitValue(l.field, part, *video, selectedAudio)
				if value == "" {
					continue
				}
				failed := false
				op := ""
				switch l.comparison {
				case "UpperBound", "LowerBound":
					a, _ := strconv.ParseFloat(value, 64)
					b, _ := strconv.ParseFloat(l.value, 64)
					if l.comparison == "UpperBound" {
						failed = a > b
						op = ">"
					} else {
						failed = a < b
						op = "<"
					}
				case "Match":
					failed = !slices.Contains(strings.Split(l.value, "|"), value)
					op = "!="
				case "NotMatch":
					failed = slices.Contains(strings.Split(l.value, "|"), value)
					op = "=="
				}
				if failed {
					suffix := ""
					if l.list {
						suffix = " [list]"
					}
					return fmt.Sprintf("This app cannot play this item. The reason is: %s limitation applies: %s %s %s%s.", l.field, value, op, l.value, suffix)
				}
			}
		}
	}
	return ""
}

func ownerOverridesDeviceLimit(caps frontend.ClientCaps, limit deviceLimit, audio *model.Stream) bool {
	owner := caps.OwnerPlayback
	if strings.HasPrefix(limit.field, "audio.") {
		return audio != nil && owner.SupportsAudio(audio.Codec)
	}
	switch strings.ToLower(limit.field) {
	case "video.width", "video.height":
		return owner.Height
	case "video.bitrate":
		return owner.Bitrate
	case "video.bitdepth", "video.colortrc":
		return (owner.HDR && caps.HDR10) || (owner.DV && caps.DolbyVision)
	case "video.doviprofile":
		return (owner.DV || owner.DVProfiles) && caps.DolbyVision
	}
	return false
}

func deviceLimitValue(field string, p model.Part, v model.Stream, a *model.Stream) string {
	number := func(n int) string { return strconv.Itoa(n) }
	switch field {
	case "video.DOVIProfile":
		return number(v.DOVIProfile)
	case "video.width":
		return number(v.Width)
	case "video.height":
		return number(v.Height)
	case "video.bitDepth":
		return number(v.BitDepth)
	case "video.level":
		return number(v.Level)
	case "video.bitrate":
		return number(v.Bitrate)
	case "video.frameRate":
		return strconv.FormatFloat(v.FrameRate, 'f', -1, 64)
	case "video.profile":
		return v.Profile
	case "video.scanType":
		return v.ScanType
	case "video.frameRateMode":
		return "cfr"
	case "video.refFrames":
		return number(v.RefFrames)
	case "part.optimizedForStreaming":
		if p.OptimizedForStreaming != nil && *p.OptimizedForStreaming {
			return "1"
		}
	case "part.has64bitOffsets":
		if p.Has64bitOffsets != nil && *p.Has64bitOffsets {
			return "1"
		}
	case "video.anamorphic":
		if v.Anamorphic != nil && *v.Anamorphic {
			return "1"
		}
	case "video.hasScalingMatrix":
		if v.HasScalingMatrix != nil && *v.HasScalingMatrix {
			return "1"
		}
	}
	if a != nil {
		switch field {
		case "audio.channels":
			return number(a.Channels)
		case "audio.bitrate":
			return number(a.Bitrate)
		case "audio.profile":
			return a.Profile
		case "audio.samplingRate":
			return number(a.SamplingRate)
		}
	}
	return "0"
}

func deviceProfile(pr *Request) (devicePlaybackRule, bool) {
	// Android is not the Quest player's legacy profile. Use its registry
	// caps and request declarations instead of the legacy Android XML limits.
	if playbackCaps(pr, nil).id == "meta-quest" {
		return devicePlaybackRule{}, false
	}
	name := resolvedPlayerProfile(pr)
	rule, ok := devicePlaybackRules[name]
	return rule, ok
}

func mergeProfileList(existing, add string) string {
	if add == "" {
		return existing
	}
	var parts []string
	if existing != "" {
		parts = strings.Split(existing, ",")
	}
	for _, item := range strings.Split(add, ",") {
		item = strings.TrimSpace(item)
		if item != "" && !profileContains(strings.Join(parts, ","), item) {
			parts = append(parts, item)
		}
	}
	return strings.Join(parts, ",")
}

func deviceProfileTargets(rule devicePlaybackRule, extra string) []deviceMediaRule {
	targets := slices.Clone(rule.output)
	targetMatches := func(r deviceMediaRule, a map[string]string) bool {
		if ctx := a["context"]; ctx != "" && ctx != "all" && r.context != "" && r.context != "all" && r.context != ctx {
			return false
		}
		if proto := a["protocol"]; proto != "" && r.protocol != proto {
			return false
		}
		if ct := a["container"]; ct != "" && r.container != "" && !profileContains(r.container, ct) {
			return false
		}
		return true
	}
	for _, d := range ParseProfileExtra(extra) {
		a := d.Args
		if typ := a["type"]; typ != "" && typ != "videoProfile" {
			continue
		}
		switch d.Verb {
		case "add-transcode-target":
			next := deviceMediaRule{container: a["container"], video: a["videoCodec"], audio: a["audioCodec"], subtitle: a["subtitleCodec"], protocol: a["protocol"], context: a["context"]}
			if strings.EqualFold(a["replace"], "true") {
				targets = slices.DeleteFunc(targets, func(r deviceMediaRule) bool {
					return targetMatches(r, map[string]string{"context": a["context"], "protocol": a["protocol"]})
				})
			}
			targets = append(targets, next)
		case "add-transcode-target-codec", "append-transcode-target-codec", "add-transcode-target-audio-codec", "append-transcode-target-audio-codec":
			matched := false
			for i := range targets {
				if targetMatches(targets[i], a) {
					targets[i].video = mergeProfileList(targets[i].video, a["videoCodec"])
					targets[i].audio = mergeProfileList(targets[i].audio, a["audioCodec"])
					targets[i].subtitle = mergeProfileList(targets[i].subtitle, a["subtitleCodec"])
					matched = true
				}
			}
			if !matched && a["protocol"] != "" {
				targets = append(targets, deviceMediaRule{container: a["container"], video: a["videoCodec"], audio: a["audioCodec"], subtitle: a["subtitleCodec"], protocol: a["protocol"], context: a["context"]})
			}
		}
	}
	return targets
}

func (r deviceMediaRule) streamsOver(protocol string) bool {
	return r.protocol == protocol && (r.context == "" || r.context == "streaming" || r.context == "all")
}

// profileTarget selects a streaming target in declaration order. Static download
// targets cannot authorize a streaming conversion.
func profileTarget(rule devicePlaybackRule, pr *Request, protocol string) *deviceMediaRule {
	var picked *deviceMediaRule
	for _, r := range deviceProfileTargets(rule, pr.ProfileExtra) {
		if r.streamsOver(protocol) {
			if picked == nil {
				t := r
				picked = &t
				continue
			}
			picked.container = mergeProfileList(picked.container, r.container)
			picked.video = mergeProfileList(picked.video, r.video)
			picked.audio = mergeProfileList(picked.audio, r.audio)
			picked.subtitle = mergeProfileList(picked.subtitle, r.subtitle)
		}
	}
	return picked
}

// dv5ToneMapper is implemented by an encoder that reports whether it can
// convert Dolby Vision profile 5 to SDR (transcode.Manager).
type dv5ToneMapper interface{ ToneMapsDolbyVisionProfile5() bool }

// dv5CannotConvert reports a Dolby Vision profile 5 source that this server
// cannot convert for target. A target carrying the source codec keeps the
// picture. Any other target is an SDR conversion, which PMS and Ether serve
// by tone-mapping through the RPU; only an encoder without that mapper must
// refuse. An encoder that does not report the capability is checked again
// when the conversion starts.
func (s *Server) dv5CannotConvert(info frontend.MediaInfo, target *deviceMediaRule) bool {
	v := info.Video()
	if v == nil || v.DolbyVisionProfile != 5 || target == nil || profileContains(target.video, plexCodec(v.Codec)) {
		return false
	}
	tm, ok := s.transcoder().(dv5ToneMapper)
	return ok && !tm.ToneMapsDolbyVisionProfile5()
}

// profileDecisionError retains the per-family decision code when a profile has
// no streaming target, or the encoder cannot convert the source's colour.
type profileDecisionError struct {
	direct  string
	code    int
	message string
}

func (e *profileDecisionError) Error() string { return e.message }

// nativeAppleTVRule adds the enhanced player's formats to the legacy tvOS
// profile. Request-local profile directives are applied after these defaults.
func nativeAppleTVRule(rule devicePlaybackRule, p *playRequest, video *frontend.StreamInfo) devicePlaybackRule {
	c := p.caps
	if c.SupportsContainer(frontend.ContainerMatroska) {
		rule.direct = append(slices.Clone(rule.direct), deviceMediaRule{
			container: frontend.ContainerMatroska,
			video:     strings.Join(c.VideoCodecs, ","),
			audio:     strings.Join(c.AudioCodecs, ","),
			subtitle:  strings.Join(c.SubtitleCodecs, ","),
		})
	}
	if c.SupportsVideo("hevc") && !strings.HasPrefix(strings.ToLower(c.Model), "appletv5,") {
		if video != nil && video.Codec == "hevc" && len(p.caps.HLSContainers) == 0 {
			container := frontend.ContainerMatroska
			if frontend.CanCopyDV81InFMP4HLS(video, c) {
				container = frontend.ContainerFMP4
			}
			p.caps.HLSContainers = []string{container}
		}
		rule.output = append(slices.Clone(rule.output), deviceMediaRule{
			container: frontend.ContainerMatroska,
			video:     "hevc", audio: "aac,ac3,eac3", protocol: frontend.ProtocolHLS, context: "streaming",
		})
	}
	return rule
}

func (s *Server) applyDeviceProfile(pr *Request, t *frontend.Title, ps *frontend.PlaySession, p *playRequest) error {
	if ps == nil || ps.Info.Video() == nil {
		return nil
	}
	video := ps.Info.Video()
	profile := resolvedPlayerProfile(pr)
	rule, ok := deviceProfile(pr)
	nativeAppleTV := (profile == "tvOS" || profile == "Generic" || profile == "") &&
		strings.EqualFold(pr.Product, "Plex for Apple TV") && p.protocol == frontend.ProtocolHLS
	if nativeAppleTV {
		rule, ok = devicePlaybackRules["tvOS"]
	}
	if !ok {
		if !p.opts.DirectPlay && pr.ProfileExtra != "" {
			applyExtraTranscodeTargetLimits(pr.ProfileExtra, p.protocol, nil, ps.Info, p)
		}
		return nil
	}
	// The Apple TV version picker requests converted delivery even if the
	// selected picture can be carried in HLS. Keep Direct Play disabled and
	// let the normal remux checks enforce the device and requested limits.
	explicitVersionCopy := nativeAppleTV && !frontend.IsAutoVersionSelector(p.variantRelease) &&
		!p.opts.DirectPlay && !p.opts.DirectStream &&
		(video.Codec == "h264" || video.Codec == "hevc") && p.caps.SupportsVideo(video.Codec)
	if nativeAppleTV {
		rule = nativeAppleTVRule(rule, p, video)
		if explicitVersionCopy {
			p.opts.DirectStream = true
		}
		if p.mde && p.opts.DirectPlay && p.opts.DirectStream && slices.ContainsFunc(ParseProfileExtra(pr.ProfileExtra), func(d Directive) bool {
			a := d.Args
			target := deviceMediaRule{protocol: a["protocol"], context: a["context"]}
			return d.Verb == "add-transcode-target" && (a["type"] == "" || a["type"] == "videoProfile") &&
				target.streamsOver(frontend.ProtocolHLS) && slices.Contains(splitList(a["container"]), frontend.ContainerMatroska)
		}) {
			p.opts.PreferHLSCopyContainer = frontend.ContainerMatroska
		}
		if len(p.caps.TranscodeVideoCodecs) == 0 {
			if target := profileTarget(rule, pr, p.protocol); target != nil {
				p.caps.TranscodeVideoCodecs = splitList(target.video)
			}
		}
	}
	if profile == "Android" && (clientcaps.AndroidMobile(p.caps) || plexAndroidTVClient(pr)) && p.caps.MaxHeight > 1080 {
		// The legacy named profile supplies fallback dimensions. Keep all
		// request-local limits when extending it with the modern decoder profile.
		rule.limits = slices.DeleteFunc(slices.Clone(rule.limits), func(l deviceLimit) bool {
			return l.field == "video.width" || l.field == "video.height"
		})
	}
	if profile == "Android" && plexAndroidTVClient(pr) && p.protocol == frontend.ProtocolHLS &&
		(p.directPlayFallback || p.opts.ForceAudioEncode) {
		// The implicit Android HLS target describes older phones. Use the
		// TV decoder capabilities for this retry when the app gives no HLS
		// codec list, leaving explicit target declarations in charge.
		video := streamingVideoTarget(pr.ProfileExtra, p.protocol)
		audio := streamingAudioTarget(pr.ProfileExtra, p.protocol)
		rule.output = slices.Clone(rule.output)
		for i, target := range rule.output {
			if !target.streamsOver(p.protocol) {
				continue
			}
			if len(video) == 0 && len(p.caps.VideoCodecs) > 0 {
				rule.output[i].video = strings.Join(p.caps.VideoCodecs, ",")
			}
			if len(audio) == 0 && len(p.caps.TranscodeAudioCodecs) == 0 {
				for _, codec := range []string{"ac3", "eac3"} {
					if p.caps.SupportsAudio(codec) {
						rule.output[i].audio = mergeProfileList(rule.output[i].audio, codec)
					}
				}
			}
		}
	}
	if p.mde {
		if p.opts.DirectPlay {
			audio := selectedAudioStream(ps.Info, frontend.Decision{AudioStream: p.opts.AudioStream})
			if nativeAppleTV && !p.caps.ConvertSurroundAudio && len(p.caps.AudioCodecs) > 0 &&
				!p.caps.SupportsAudio("dts") && pr.ClientCapabilities == "" && pr.ProfileExtra == "" &&
				appleTVHEVCStereoDTS(ps.Info, audio) {
				// PMS accepts the original MKV with stereo DTS. Keep the
				// existing audio target for any segmented fallback.
				if len(p.caps.TranscodeAudioCodecs) == 0 {
					p.caps.TranscodeAudioCodecs = slices.Clone(p.caps.AudioCodecs)
				}
				p.caps.AudioCodecs = addUnique(p.caps.AudioCodecs, "dts")
			}
			if p.opts.ForceAudioEncode {
				applyExtraTranscodeTargetLimits(pr.ProfileExtra, p.protocol, profileTarget(rule, pr, p.protocol), ps.Info, p)
			}
			return nil
		}
		target := profileTarget(rule, pr, p.protocol)
		if s.dv5CannotConvert(ps.Info, target) {
			return &profileDecisionError{direct: textDirectPlayDisable, code: 2003, message: "File is unplayable. DoVi (Profile 5) color space is not supported."}
		}
		if profile != "Generic" || nativeAppleTV {
			// Profile-extra codec directives append to the named player's
			// built-in target; they are not a complete replacement for it.
			// Keep that merged output contract for MDE too. In particular,
			// Plex for Roku advertises AV1 as an appended HLS target while
			// Roku-7.x supplies the baseline H.264 target. Treating the raw
			// append as the whole target makes an H.264 source transcode
			// instead of being copied.
			if target != nil && target.video != "" && (!nativeAppleTV || len(p.caps.TranscodeVideoCodecs) == 0) {
				p.caps.TranscodeVideoCodecs = splitList(target.video)
			}
			applyExtraTranscodeTargetLimits(pr.ProfileExtra, p.protocol, target, ps.Info, p)
			if strings.EqualFold(pr.Platform, "Roku") {
				// MDE requests carry only profile deltas. The named Roku target is
				// still the output contract for both progressive and HLS delivery:
				// Roku-7.x HLS permits AAC/MP3, not E-AC-3. Leaving HLS unrestricted
				// copied Atmos E-AC-3 into MPEG-TS that Roku fetched and then rejected.
				applyMDEAudioTarget(extendDeviceProfile(rule, pr.ProfileExtra), target, p)
			}
			return nil
		}
	}
	rule = extendDeviceProfile(rule, pr.ProfileExtra)
	if (profile == "Generic" || profile == "Android") &&
		plexAndroidTVClient(pr) && p.caps.SupportsAudio("truehd") && androidTVTrueHDFileDecoder(pr) {
		// Legacy Android describes an AAC-only MP4 player. Modern Android TV
		// can read a Matroska file with declared TrueHD passthrough, even
		// when it uses that base profile or omits hasMDE.
		if a := selectedAudioStream(ps.Info, frontend.Decision{AudioStream: p.opts.AudioStream}); a != nil &&
			a.Codec == "truehd" && ps.Info.Container == frontend.ContainerMatroska && p.caps.SupportsContainer(ps.Info.Container) {
			audio := make([]string, 0, len(p.caps.AudioCodecs))
			for _, codec := range p.caps.AudioCodecs {
				audio = addUnique(audio, plexCodec(codec))
			}
			rule.selectAudio = true
			rule.direct = append(rule.direct, deviceMediaRule{
				container: frontend.ContainerMatroska,
				video:     strings.Join(p.caps.VideoCodecs, ","),
				audio:     strings.Join(audio, ","),
			})
		}
	}
	if clientcaps.AndroidMobile(p.caps) {
		for i, limit := range rule.limits {
			if limit.field == "video.level" && normalizeCodec(limit.codec) == "hevc" {
				if level, err := strconv.Atoi(limit.value); err == nil {
					rule.limits[i].value = strconv.Itoa(androidDecoderLevel(limit.codec, level))
				}
			}
		}
	}
	// Named profiles describe older devices. Carry model-backed AV1 into
	// a supported file container while keeping the profile's other limits.
	if v := ps.Info.Video(); v != nil && normalizeCodec(v.Codec) == "av1" &&
		p.caps.SupportsVideo("av1") && p.caps.SupportsContainer(ps.Info.Container) &&
		(ps.Info.Container == "mp4" || ps.Info.Container == "mkv") {
		for i := range rule.direct {
			direct := &rule.direct[i]
			if direct.video != "" && profileContains(direct.container, ps.Info.Container) &&
				!profileContains(direct.video, "av1") {
				direct.video += ",av1"
			}
		}
	}
	if p.caps.ConvertSurroundAudio {
		for i := range rule.direct {
			rule.direct[i].audio = strings.Join(frontend.FilterOutSurroundAudio(splitList(rule.direct[i].audio)), ",")
		}
	}
	source := s.decisionMedia(t, ps, frontend.Decision{Kind: frontend.DecisionDirectPlay, VideoCopy: true, AudioCopy: true, Container: ps.Info.Container}, *p, pr.User, "")
	sel := selection{audio: -1, subtitle: -1, subtitleSet: true}
	for i, st := range ps.Info.Streams {
		if st.Type == "audio" && st.Index == p.opts.AudioStream {
			sel.audio = i
		}
		if st.Type == "subtitle" && st.Index == p.opts.SubtitleStream {
			sel.subtitle = i
		}
	}
	if len(source.Part) > 0 {
		source.Part[0].Stream, _ = s.renderStreamsWithMode(t.Key, source.Part[0].ID, ps.Info, sel, pr.User, estimatedAudioAll)
	}
	explicit := false
	if pr.User != nil {
		explicit = s.selections.get(pr.User.ID, int64(p.key)).audioSet
	}
	reason := rule.directReason(source, p.opts.AudioStream, p.opts.SubtitleStream, explicit, p.caps)
	if !p.opts.DirectPlay {
		reason = textDirectPlayDisable
	}
	target := profileTarget(rule, pr, p.protocol)
	p.profileResult = &deviceProfileResult{reason: reason, target: target}
	if reason == "" {
		// A file accepted by this concrete profile is not constrained by the
		// fallback registry for requests that did not carry a profile.
		if !p.caps.OwnerPlayback.Containers {
			p.caps.Containers = addUnique(p.caps.Containers, ps.Info.Container)
		}
		for _, st := range ps.Info.Streams {
			if st.Type == "video" && !p.caps.OwnerPlayback.Video {
				p.caps.VideoCodecs = addUnique(p.caps.VideoCodecs, st.Codec)
			}
			if st.Type == "audio" {
				if st.Codec == "truehd" && plexAndroidTVClient(pr) && !p.caps.SupportsAudio("truehd") {
					continue
				}
				if !p.caps.ConvertSurroundAudio || !frontend.IsSurroundAudioCodec(st.Codec) {
					p.caps.AudioCodecs = addUnique(p.caps.AudioCodecs, st.Codec)
				}
			}
		}
		return nil
	}
	p.opts.DirectPlay = false
	if rule.refuseConversion {
		return &frontend.NoCompatiblePathError{
			RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "direct", Reasons: []string{reason}}},
		}
	}
	if target == nil {
		return &profileDecisionError{direct: reason, code: 4005, message: "Cannot convert this item. No conversion profile found for protocol " + p.protocol + "."}
	}
	if s.dv5CannotConvert(ps.Info, target) {
		return &profileDecisionError{direct: reason, code: 2003, message: "File is unplayable. DoVi (Profile 5) color space is not supported."}
	}
	// Output order is significant; the first declared codec is the preferred
	// target, independently of direct-play codec compatibility.
	if nativeAppleTV && len(p.caps.TranscodeVideoCodecs) > 0 {
		if !explicitVersionCopy {
			p.caps.VideoCodecs = slices.Clone(p.caps.TranscodeVideoCodecs)
		}
	} else if target.video != "" {
		p.caps.VideoCodecs = splitList(target.video)
		if profileContains(target.video, "*") {
			if v := ps.Info.Video(); v != nil {
				p.caps.VideoCodecs = addUnique(p.caps.VideoCodecs, v.Codec)
			}
		}
		p.caps.TranscodeVideoCodecs = append([]string(nil), p.caps.VideoCodecs...)
	}
	if target.audio != "" {
		codecs := splitList(target.audio)
		if p.caps.ConvertSurroundAudio {
			codecs = frontend.FilterOutSurroundAudio(codecs)
			if len(codecs) == 0 {
				codecs = []string{"aac"}
			}
		}
		p.caps.TranscodeAudioCodecs = codecs
	}
	applyDeviceTargetLimits(rule, target, ps.Info, p)
	applyExtraTranscodeTargetLimits(pr.ProfileExtra, p.protocol, target, ps.Info, p)
	return nil
}

func profileErrorContainer(pr *Request, p playRequest, e *profileDecisionError) *model.MediaContainer {
	mc := libraryContainer()
	mc.Extra = []model.Attr{model.A("directPlayDecisionCode", 3000), model.A("directPlayDecisionText", e.direct), model.A("generalDecisionCode", 2000), model.A("generalDecisionText", "Neither direct play nor conversion is available."), model.A("transcodeDecisionCode", e.code), model.A("transcodeDecisionText", e.message), model.A("resourceSession", cmp.Or(pr.SessionID, pr.ClientID))}
	mc.SetDecision()
	return mc
}

// Legacy decoder declarations may provide a playable track in the selected
// language even when the selected codec needs conversion.
func (s *Server) selectLegacyDecoderAudio(pr *Request, p *playRequest, info frontend.MediaInfo) {
	if pr == nil || pr.ClientCapabilities == "" || p.audioStream != nil {
		return
	}
	if pr.User != nil && s.selections.get(pr.User.ID, int64(p.key)).audioSet {
		return
	}
	decoders := legacyAudioDecoders(pr.ClientCapabilities)
	if len(decoders) == 0 {
		return
	}
	for _, st := range info.Streams {
		if st.Type == "audio" && st.Index == p.opts.AudioStream && (slices.Contains(decoders, normalizeCodec(st.Codec)) ||
			p.caps.OwnerPlayback.SupportsAudio(st.Codec) || (st.Codec == "truehd" && plexAndroidTVClient(pr) && p.caps.SupportsAudio("truehd"))) {
			return
		}
	}
	var compatible frontend.MediaInfo
	selected := selectedAudioStream(info, frontend.Decision{AudioStream: p.opts.AudioStream})
	for _, st := range info.Streams {
		if st.Type == "audio" && slices.Contains(decoders, normalizeCodec(st.Codec)) &&
			(selected == nil || selected.Language == "" || selected.Language == "und" || sameLanguage(selected.Language, st.Language)) {
			compatible.Streams = append(compatible.Streams, st)
		}
	}
	chosen := pickAudio(compatible, s.audioLanguages(pr.User))
	if chosen < 0 {
		return
	}
	index := compatible.Streams[chosen].Index
	for i, st := range info.Streams {
		if st.Type == "audio" && st.Index == index {
			p.audioSel = i
			p.opts.AudioStream = index
			return
		}
	}
}

// applyMDEAudioTarget uses the Roku progressive stream's declared audio
// targets while keeping the MDE video capability model.
func applyMDEAudioTarget(rule devicePlaybackRule, target *deviceMediaRule, p *playRequest) {
	if target == nil || target.audio == "" {
		return
	}
	declared := splitList(target.audio)
	for _, l := range rule.limits {
		n, err := strconv.Atoi(l.value)
		if l.scope != "audio" || err != nil || n < 0 || l.comparison != "UpperBound" {
			continue
		}
		for _, codec := range strings.Split(l.codec, ",") {
			codec = normalizeCodec(codec)
			if codec != "*" && !slices.Contains(declared, codec) {
				continue
			}
			if n == 0 && codec != "*" && l.field == "audio.channels" {
				declared = slices.DeleteFunc(declared, func(c string) bool { return c == codec })
				continue
			}
			if n > 0 {
				limit := frontend.AudioLimit{Codec: codec, Name: l.field, Type: "upperBound", Value: n}
				if !slices.Contains(p.caps.AudioLimits, limit) {
					p.caps.AudioLimits = append(p.caps.AudioLimits, limit)
				}
			}
		}
	}
	// The request's audioCodec parameter is itself an explicit output target.
	if len(p.caps.TranscodeAudioCodecs) != 0 || len(declared) == 0 {
		return
	}
	var kept []string
	for _, codec := range p.caps.AudioCodecs {
		if slices.Contains(declared, normalizeCodec(codec)) {
			kept = append(kept, codec)
		}
	}
	if len(kept) == 0 {
		kept = declared
	}
	p.caps.TranscodeAudioCodecs = kept
}

func profileListHasWildcard(list string) bool {
	for _, item := range strings.Split(list, ",") {
		if strings.TrimSpace(item) == "*" {
			return true
		}
	}
	return false
}

func codecListContains(list, codec string) bool {
	want := normalizeCodec(strings.TrimSpace(codec))
	if want == "" {
		return false
	}
	if want == "*" {
		return profileListHasWildcard(list)
	}
	if profileListHasWildcard(list) {
		return true
	}
	return slices.Contains(splitList(list), want)
}

func codecListMatchesTarget(codecs, targetVideo string) bool {
	if profileListHasWildcard(codecs) {
		return true
	}
	limited := splitList(codecs)
	if len(limited) == 0 {
		return false
	}
	if profileListHasWildcard(targetVideo) {
		return true
	}
	for _, codec := range limited {
		if codecListContains(targetVideo, codec) {
			return true
		}
	}
	return false
}

func limitCoversAllTargetCodecs(codecs, targetVideo string) bool {
	if profileListHasWildcard(codecs) {
		return true
	}
	if profileListHasWildcard(targetVideo) {
		return false
	}
	target := splitList(targetVideo)
	if len(target) == 0 {
		return false
	}
	limited := splitList(codecs)
	for _, codec := range target {
		if !slices.Contains(limited, codec) {
			return false
		}
	}
	return true
}

func applyDeviceTargetLimits(rule devicePlaybackRule, target *deviceMediaRule, info frontend.MediaInfo, p *playRequest) {
	for _, l := range rule.limits {
		n, err := strconv.Atoi(l.value)
		if err != nil || n <= 0 || l.comparison != "UpperBound" {
			continue
		}
		if l.scope == "audio" {
			for _, codec := range strings.Split(l.codec, ",") {
				if strings.TrimSpace(codec) != "*" && !codecListContains(target.audio, codec) {
					continue
				}
				p.caps.AudioLimits = append(p.caps.AudioLimits, frontend.AudioLimit{Codec: normalizeCodec(codec), Name: l.field, Type: "upperBound", Value: n})
			}
			continue
		}
		if l.scope != "video" || !codecListMatchesTarget(l.codec, target.video) {
			continue
		}
		source := fmt.Sprintf("device profile target limit (%s=%s)", l.field, l.value)
		switch l.field {
		case "video.height":
			limitTargetHeight(&p.caps, l.codec, target.video, n, false, source)
		case "video.width":
			if v := info.Video(); v != nil && v.Width > 0 {
				limitTargetHeight(&p.caps, l.codec, target.video, v.Height*n/v.Width, false, source)
			}
		case "video.level":
			limitTargetLevel(&p.caps, l.codec, target.video, n, false, source)
		case "video.bitrate":
			limitTargetBitrate(&p.caps, &p.opts, l.codec, target.video, n, false)
		}
	}
}

// limitTargetHeight applies a target's height bound to the codecs it names. A
// bound on H.264 says nothing about HEVC or AV1 sent to the same target, so it
// caps the whole picture only when it covers every codec the target carries.
// decoderOnly keeps non-wildcard bounds on their named codecs.
func limitTargetHeight(caps *frontend.ClientCaps, codecs, targetVideo string, height int, decoderOnly bool, source string) {
	if height <= 0 {
		return
	}
	if profileListHasWildcard(codecs) || (!decoderOnly && limitCoversAllTargetCodecs(codecs, targetVideo)) {
		if caps.MaxHeight == 0 || height < caps.MaxHeight {
			caps.MaxHeight = height
			caps.ExplicitMaxHeight = true
			caps.MaxHeightSource = source
		}
		return
	}
	for _, codec := range splitList(codecs) {
		if !codecListContains(targetVideo, codec) {
			continue
		}
		if caps.VideoMaxHeights == nil {
			caps.VideoMaxHeights = map[string]int{}
		}
		if old := caps.VideoMaxHeights[codec]; old == 0 || height < old {
			caps.VideoMaxHeights[codec] = height
		}
	}
}

// limitTargetLevel records codec-scoped video.level upper bounds and derives
// each matched codec's height limit without letting a wildcard H.264 level
// scale cap HEVC or AV1 pictures.
func limitTargetLevel(caps *frontend.ClientCaps, codecs, targetVideo string, level int, decoderOnly bool, source string) {
	if level <= 0 {
		return
	}
	var matched []string
	if profileListHasWildcard(codecs) {
		if codecListContains(targetVideo, "h264") {
			matched = []string{"h264"}
		}
	} else {
		for _, codec := range splitList(codecs) {
			if codecListContains(targetVideo, codec) {
				matched = append(matched, codec)
			}
		}
	}
	for _, codec := range matched {
		n := level
		if clientcaps.AndroidMobile(*caps) {
			n = androidDecoderLevel(codec, n)
		}
		if caps.VideoLevels == nil {
			caps.VideoLevels = map[string]int{}
		}
		if old := caps.VideoLevels[codec]; old == 0 || n < old {
			caps.VideoLevels[codec] = n
		}
		if h := clientcaps.DecoderLevelHeight(codec, n); h > 0 {
			limitTargetHeight(caps, codec, targetVideo, h, decoderOnly, source)
		}
	}
}

// limitTargetBitrate applies a target's video.bitrate bound globally only when
// it covers every codec the target carries; otherwise it scopes the cap to the
// named codecs so split H.264/HEVC ceilings do not cap one another.
func limitTargetBitrate(caps *frontend.ClientCaps, opts *frontend.DecideOptions, codecs, targetVideo string, kbps int, decoderOnly bool) {
	if kbps <= 0 {
		return
	}
	if profileListHasWildcard(codecs) || (!decoderOnly && limitCoversAllTargetCodecs(codecs, targetVideo)) {
		if caps.MaxBitrateKbps == 0 || kbps < caps.MaxBitrateKbps {
			caps.MaxBitrateKbps = kbps
		}
		if opts != nil && (opts.MaxBitrateKbps == 0 || kbps < opts.MaxBitrateKbps) {
			opts.MaxBitrateKbps = kbps
		}
		return
	}
	for _, codec := range splitList(codecs) {
		if !codecListContains(targetVideo, codec) {
			continue
		}
		if caps.VideoMaxBitrates == nil {
			caps.VideoMaxBitrates = map[string]int{}
		}
		if old := caps.VideoMaxBitrates[codec]; old == 0 || kbps < old {
			caps.VideoMaxBitrates[codec] = kbps
		}
	}
}

// applyExtraTranscodeTargetLimits applies X-Plex-Client-Profile-Extra
// videoTranscodeTarget upper bounds when conversion has been selected (#408).
func applyExtraTranscodeTargetLimits(extra, protocol string, target *deviceMediaRule, info frontend.MediaInfo, p *playRequest) {
	targetVideo := "*"
	if target != nil && target.video != "" {
		targetVideo = target.video
	} else if len(p.caps.TranscodeVideoCodecs) > 0 {
		targetVideo = strings.Join(p.caps.TranscodeVideoCodecs, ",")
	}
	// Android TV and Apple TV name a decoder here even when it is the target's only codec.
	decoderOnly := plexAndroidTVProduct(p.caps.Product) || strings.EqualFold(p.caps.Product, "Plex for Apple TV")
	for _, d := range ParseProfileExtra(extra) {
		if d.Verb != "add-limitation" {
			continue
		}
		a := d.Args
		scope := a["scope"]
		if (scope != "videoTranscodeTarget" && !(scope == "videoCodec" && strings.EqualFold(strings.TrimSpace(a["protocol"]), protocol))) || !strings.EqualFold(a["type"], "upperBound") {
			continue
		}
		if ctx := a["context"]; ctx != "" && ctx != "all" && ctx != "streaming" {
			continue
		}
		if proto := a["protocol"]; proto != "" && proto != protocol {
			continue
		}
		n, err := strconv.Atoi(limitationValue(a))
		if err != nil || n <= 0 {
			continue
		}
		sn := a["scopeName"]
		if sn == "" {
			sn = "*"
		}
		if !codecListMatchesTarget(sn, targetVideo) {
			continue
		}
		source := formatLimitationSource(a["scope"], a["scopeName"], a["name"], limitationValue(a))
		switch a["name"] {
		case "video.height":
			limitTargetHeight(&p.caps, sn, targetVideo, n, decoderOnly, source)
		case "video.width":
			height := widthBoundHeight(n)
			if v := info.Video(); v != nil && v.Width > 0 {
				height = v.Height * n / v.Width
			}
			limitTargetHeight(&p.caps, sn, targetVideo, height, decoderOnly, source)
		case "video.level":
			limitTargetLevel(&p.caps, sn, targetVideo, n, decoderOnly, source)
		case "video.bitrate":
			limitTargetBitrate(&p.caps, &p.opts, sn, targetVideo, n, decoderOnly)
		}
	}
}

func extendDeviceProfile(rule devicePlaybackRule, extra string) devicePlaybackRule {
	// Clone the slices before adding request-local declarations to shared rules.
	rule.direct = append([]deviceMediaRule(nil), rule.direct...)
	rule.limits = append([]deviceLimit(nil), rule.limits...)
	for _, d := range ParseProfileExtra(extra) {
		a := d.Args
		switch d.Verb {
		case "add-direct-play-profile":
			if a["type"] != "" && a["type"] != "videoProfile" {
				continue
			}
			rule.direct = append(rule.direct, deviceMediaRule{container: a["container"], video: a["videoCodec"], audio: a["audioCodec"], subtitle: a["subtitleCodec"], protocol: a["protocol"]})
		case "add-limitation":
			scope := map[string]string{"videoCodec": "video", "audioCodec": "audio", "videoAudioCodec": "audio", "videoContainer": "part"}[a["scope"]]
			if scope == "" {
				continue
			}
			comparison := map[string]string{"upperbound": "UpperBound", "lowerbound": "LowerBound", "match": "Match", "notmatch": "NotMatch"}[strings.ToLower(a["type"])]
			_, list := a["list"]
			sn := a["scopeName"]
			if strings.EqualFold(a["replace"], "true") {
				rule.limits = slices.DeleteFunc(rule.limits, func(l deviceLimit) bool {
					return l.scope == scope && strings.EqualFold(normalizeCodec(l.codec), normalizeCodec(sn)) && l.field == a["name"]
				})
			}
			rule.limits = append(rule.limits, deviceLimit{scope: scope, codec: sn, field: a["name"], comparison: comparison, value: limitationValue(a), list: list})
		}
	}
	return rule
}
