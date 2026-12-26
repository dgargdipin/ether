package transcode

import (
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// HLS segment containers reported in core.Decision.Container.
const (
	ContainerMPEGTS   = "mpegts"
	ContainerFMP4     = "fmp4"
	ContainerMatroska = "mkv"
)

// Policy is the server-side input to Decide that is not per request.
type Policy struct {
	// RemoteMaxBitrateKbps caps streams to clients outside the LAN; 0 = none.
	RemoteMaxBitrateKbps int
	// HEVCEncoder is true when HEVC can be encoded in real time (Manager
	// sets it only for hardware encoders). It is required to keep HDR in a
	// transcode; without it HDR is tone-mapped to SDR H.264.
	HEVCEncoder bool
	// HEVCHardware is true when HEVC encoding is hardware accelerated, which
	// makes HEVC a good target for 4K transcodes.
	HEVCHardware bool
	// DolbyVisionConversion is set when dovi_tool is available.
	DolbyVisionConversion bool
}

// Dynamic range of a video stream.
const (
	rangeSDR   = "sdr"
	rangeHDR10 = "hdr10"
	rangeHLG   = "hlg"
	rangeDV    = "dv"
)

// dynamicRange classifies a video stream.
func dynamicRange(v *core.StreamInfo) string {
	if v == nil {
		return rangeSDR
	}
	if v.DolbyVision {
		return rangeDV
	}
	switch v.ColorTransfer {
	case "smpte2084":
		return rangeHDR10
	case "arib-std-b67":
		return rangeHLG
	}
	return rangeSDR
}

// dvBaseLayer reports the picture a non-DV decoder can render.
func dvBaseLayer(v *core.StreamInfo) (string, bool) {
	base := core.DolbyVisionBaseRange(v)
	return base, base != ""
}

// isHDR reports whether the stream needs an HDR display (or tone mapping).
func isHDR(v *core.StreamInfo) bool { return dynamicRange(v) != rangeSDR }

// encodedRange is the dynamic range of the picture ffmpeg decodes for an
// encode: a Dolby Vision stream decodes to its base layer (SDR, HDR10 or
// HLG); profile 5, which has none, stays rangeDV. Tone mapping an SDR base
// layer, or tagging it HDR10, would wreck its colours.
func encodedRange(v *core.StreamInfo) string {
	r := dynamicRange(v)
	if r == rangeDV {
		if base, ok := dvBaseLayer(v); ok {
			return base
		}
	}
	return r
}

// keepsHDR reports whether an encode can keep the decoded picture's HDR
// (HEVC with HDR10/HLG metadata) rather than tone map it.
func keepsHDR(v *core.StreamInfo) bool {
	r := encodedRange(v)
	return r == rangeHDR10 || r == rangeHLG
}

// rangeOK checks the video's dynamic range against the client. It returns
// "" when it can be shown as is, else the reason it cannot.
func rangeOK(v *core.StreamInfo, caps core.ClientCaps, original bool) string {
	switch dynamicRange(v) {
	case rangeSDR:
		return ""
	case rangeHDR10, rangeHLG:
		if caps.HDR10 {
			return ""
		}
		return fmt.Sprintf("client lacks HDR (%s source)", hdrLabel(v))
	case rangeDV:
		if supportsDVStream(caps, v, original) {
			return ""
		}
		base, ok := dvBaseLayer(v)
		velaRequiresBase := caps.Protocol == "vela" && (caps.DolbyVisionBaseOnly || caps.DVProfilesExplicit || len(caps.DVProfileVariants) > 0)
		if (androidClient(caps) || velaRequiresBase) && !hasHDR10Base(v, caps) {
			return fmt.Sprintf("client lacks compatible Dolby Vision variant (profile %d): video conversion required", v.DolbyVisionProfile)
		}
		if !ok {
			return fmt.Sprintf("client lacks Dolby Vision (profile %d has no compatible base layer)", v.DolbyVisionProfile)
		}
		if base == rangeSDR || caps.HDR10 {
			return ""
		}
		return "client lacks Dolby Vision and HDR"
	}
	return ""
}

func hdrLabel(v *core.StreamInfo) string {
	switch dynamicRange(v) {
	case rangeHDR10:
		return "HDR10"
	case rangeHLG:
		return "HLG"
	case rangeDV:
		if v.DolbyVisionProfile > 0 {
			return fmt.Sprintf("Dolby Vision profile %d", v.DolbyVisionProfile)
		}
		return "Dolby Vision"
	}
	return "SDR"
}

// hlsVideoOK reports whether a video codec can be carried in HLS segments.
func hlsVideoOK(codec string) bool {
	switch codec {
	case "h264", "hevc", "av1", "vp9":
		return true
	}
	return false
}

// hlsAudioOK reports whether an audio codec can be carried in HLS segments
// (in at least one of TS or fMP4).
func hlsAudioOK(codec string) bool {
	switch codec {
	case "aac", "ac3", "eac3", "mp3", "flac", "opus", "alac":
		return true
	}
	return false
}

// matroskaAudioOK reports audio Matroska carries beyond hlsAudioOK.
// TrueHD/MLP may be copied into files, but not segmented Matroska: their
// sub-millisecond packets produce non-monotonic DTS in the stream segment
// muxer and silent playback, regardless of the client's decoder support.
func matroskaAudioOK(codec string, segmented bool) bool {
	switch codec {
	case "truehd", "mlp":
		return !segmented
	case "dts", "vorbis":
		return true
	}
	return hlsAudioOK(codec) || strings.HasPrefix(codec, "pcm")
}

// segmentContainer picks TS or fMP4 segments. Apple requires fMP4 for HEVC
// in HLS; AV1/VP9 and FLAC/Opus only exist in fMP4.
func segmentContainer(videoCodec, audioCodec string) string {
	switch videoCodec {
	case "hevc", "av1", "vp9":
		return ContainerFMP4
	}
	switch audioCodec {
	case "flac", "opus", "alac":
		return ContainerFMP4
	}
	return ContainerMPEGTS
}

// SelectedAudioChannels returns the channel count of the stream the encoder would use.
func SelectedAudioChannels(info core.MediaInfo, idx int) int {
	if audio := pickAudio(info, idx); audio != nil {
		return audio.Channels
	}
	return 0
}

// pickAudio returns the selected audio stream: the requested index when it
// is an audio stream, else the profile language, file default, or first track.
func pickAudio(info core.MediaInfo, idx int) *core.StreamInfo {
	var first, def *core.StreamInfo
	for i := range info.Streams {
		s := &info.Streams[i]
		if s.Type != "audio" {
			continue
		}
		if idx >= 0 && s.Index == idx {
			return s
		}
		if first == nil {
			first = s
		}
		if s.Default && def == nil {
			def = s
		}
	}
	if pos := releasepolicy.AudioPositionForLanguage(info, info.PreferredAudioLanguage); pos >= 0 {
		return &info.Streams[pos]
	}
	if def != nil {
		return def
	}
	return first
}

// pickSubtitle returns the requested subtitle stream, or nil.
func pickSubtitle(info core.MediaInfo, idx int) *core.StreamInfo {
	if idx < 0 {
		return nil
	}
	for i := range info.Streams {
		s := &info.Streams[i]
		if s.Type == "subtitle" && s.Index == idx {
			return s
		}
	}
	return nil
}

// audioTarget prefers Dolby for surround when it can keep up to 5.1,
// then chooses the target that keeps the most input channels. AAC is the
// preferred stereo target.
func audioTarget(caps core.ClientCaps, src *core.StreamInfo) string {
	if src != nil && src.Channels > 2 {
		best, channels := "", 0
		for _, codec := range []string{"eac3", "ac3", "aac", "opus", "flac", "mp3"} {
			if caps.SupportsAudio(codec) {
				d := core.Decision{AudioCodec: codec, AudioChannels: targetAudioChannels(codec, src, caps)}
				applyAudioLimits(&d, src, caps)
				ch := decisionAudioChannels(d, src)
				if ch >= min(src.Channels, 6) {
					return codec
				}
				if ch > channels {
					best, channels = codec, ch
				}
			}
		}
		if best != "" {
			return best
		}
	}
	switch {
	case caps.SupportsAudio("aac") || len(caps.AudioCodecs) == 0:
		return "aac"
	case caps.SupportsAudio("ac3"):
		return "ac3"
	case caps.SupportsAudio("eac3"):
		return "eac3"
	case caps.SupportsAudio("mp3"):
		return "mp3"
	case caps.SupportsAudio("opus"):
		return "opus"
	case caps.SupportsAudio("flac"):
		return "flac"
	}
	return "aac"
}

func losslessAudio(a *core.StreamInfo) bool {
	if a == nil {
		return false
	}
	switch a.Codec {
	case "flac", "truehd", "mlp", "dtshd", "dts-hd", "dtshd_ma", "dca-ma", "alac", "wavpack", "ape", "tta", "als", "wmalossless":
		return true
	case "dts", "dca":
		return strings.HasPrefix(strings.ToLower(a.Profile), "dts-hd ma")
	}
	return a.Codec == "pcm" || strings.HasPrefix(a.Codec, "pcm_")
}

// lossyAudioTarget uses the streaming decoder list, including its channel limits.
func lossyAudioTarget(caps core.ClientCaps, src *core.StreamInfo) string {
	if len(caps.AudioCodecs) == 0 {
		return "aac"
	}
	var codecs []string
	for _, codec := range []string{"eac3", "ac3", "aac", "opus", "mp3"} {
		if caps.SupportsAudio(codec) {
			codecs = append(codecs, codec)
		}
	}
	if len(codecs) == 0 {
		return ""
	}
	caps.AudioCodecs = codecs
	return audioTarget(caps, src)
}

// audioOnlyTarget picks the target codec for an audio-only transcode. When the
// client explicitly requested a codec-specific progressive container (such as
// mp3, ogg, opus, or flac) and accepts its codec, honor that container's codec
// before falling back to audioTarget.
func audioOnlyTarget(caps core.ClientCaps, opts core.DecideOptions, src *core.StreamInfo) string {
	if opts.Protocol == core.ProtocolHTTP {
		for _, raw := range caps.HLSContainers {
			switch normalizeHTTPAudioContainer(raw) {
			case "mp3":
				if len(caps.AudioCodecs) == 0 || caps.SupportsAudio("mp3") {
					return "mp3"
				}
			case "opus", "ogg":
				if len(caps.AudioCodecs) == 0 || caps.SupportsAudio("opus") {
					return "opus"
				}
			case "flac":
				if len(caps.AudioCodecs) == 0 || caps.SupportsAudio("flac") {
					return "flac"
				}
			case "aac":
				if len(caps.AudioCodecs) == 0 || caps.SupportsAudio("aac") {
					return "aac"
				}
			}
		}
	}
	return audioTarget(caps, src)
}

// outputChannels is the channel count an audio encoder produces.
func outputChannels(codec string, src *core.StreamInfo) int {
	ch := 2
	if src != nil && src.Channels > 0 {
		ch = src.Channels
	}
	switch codec {
	case "ac3", "eac3":
		return min(ch, 6)
	}
	if ch > 2 {
		return 2
	}
	return ch
}

// targetAudioChannels preserves surround in explicit planner decisions.
// A FLAC codec entry alone does not declare multichannel support.
func targetAudioChannels(codec string, src *core.StreamInfo, caps core.ClientCaps) int {
	if src != nil && src.Channels > 0 {
		if codec == "aac" {
			return min(src.Channels, 8)
		}
		if codec == "flac" && slices.ContainsFunc(caps.AudioLimits, func(limit core.AudioLimit) bool {
			return limit.Codec == "flac" && limit.Name == "audio.channels" && limit.Type == "upperBound" && limit.Value > 2
		}) {
			return min(src.Channels, 8)
		}
	}
	return outputChannels(codec, src)
}

// audioBitrateKbps is the encoder bitrate for a target codec and channels.
func audioBitrateKbps(codec string, channels int) int {
	switch codec {
	case "ac3":
		if channels > 2 {
			return 640
		}
		return 192
	case "eac3":
		if channels > 2 {
			return 640
		}
		return 224
	case "opus":
		if channels > 2 {
			return 320
		}
		return 128
	case "mp3":
		return 192
	}
	if channels > 2 {
		return 384
	}
	return 192
}

// copiedAudioKbps estimates a copied audio stream's bitrate.
func copiedAudioKbps(a *core.StreamInfo) int {
	if a == nil {
		return 0
	}
	if a.BitrateKbps > 0 {
		return a.BitrateKbps
	}
	return audioBitrateKbps(a.Codec, a.Channels)
}

// heightForBitrate is the largest output height worth encoding at a video
// bitrate (the "ladder").
func heightForBitrate(kbps int, codec string) int {
	for _, height := range [...]int{2160, 1080, 720, 480} {
		if kbps >= bitrateFloor(height, codec) {
			return height
		}
	}
	return 360
}

// bitrateFloor is the minimum video budget for an output height class.
func bitrateFloor(height int, codec string) int {
	var kbps int
	switch {
	case height > 1080:
		kbps = 16000
	case height > 720:
		kbps = 5000
	case height > 480:
		kbps = 2000
	case height > 360:
		kbps = 1000
	default:
		return minRungVideoKbps
	}
	if codec == "hevc" {
		kbps = kbps * 6 / 10
	}
	return kbps
}

// bitrateCeiling is the bitrate past which a height gains little.
// ProfileVideoKbps is the H.264 video target Decide uses for a quality
// profile height. Silo publishes the same number on that rung.
func ProfileVideoKbps(height int) int { return bitrateCeiling(height, "h264") }

const clientToneMapLimitReason = "tone-map output limited by client processing budget"

// PreferH264LiveRelay keeps A/53 captions when converting a UHD broadcast to
// SDR and avoids HEVC VAAPI's caption SEI bottleneck on UHD60 broadcasts.
// An invalid initial HEVC header can conceal the caption flag in a short probe.
func PreferH264LiveRelay(hw core.HWAccel, info core.MediaInfo, toneMap bool) bool {
	v := info.Video()
	if hw.Name != AccelVAAPI || !slices.Contains(hw.Encoders, "h264_vaapi") ||
		info.Container != "mpegts" || v == nil || v.Codec != "hevc" || (v.Width < 3840 && v.Height < 2160) {
		return false
	}
	return toneMap && v.A53Captions || (v.A53Captions || v.MalformedHEVC) && v.FrameRate >= 59 && encodedRange(v) == rangeSDR
}

func bitrateCeiling(height int, codec string) int {
	var k int
	switch {
	case height > 1440:
		k = 40000
	case height > 1080:
		k = 16000
	case height > 720:
		k = 10000
	case height > 480:
		k = 4000
	case height > 360:
		k = 2000
	default:
		k = 1000
	}
	if codec == "hevc" {
		k = k * 6 / 10
	}
	return k
}

func minPositive(xs ...int) int {
	m := 0
	for _, x := range xs {
		if x > 0 && (m == 0 || x < m) {
			m = x
		}
	}
	return m
}

// SDROutputHeightLimit combines the SDR display viewport with the existing
// tone-map height budget used by disc playback and encoder policy.
func SDROutputHeightLimit(v *core.StreamInfo, opts core.DecideOptions, toneMap bool) int {
	height := 0
	if toneMap {
		height = opts.ToneMapMaxHeight
	}
	if opts.SDRViewportMaxWidth < 2 || opts.SDRViewportMaxHeight < 2 || !isHDR(v) {
		return height
	}
	viewportHeight := even(opts.SDRViewportMaxHeight)
	if w, h := displaySize(v); w > opts.SDRViewportMaxWidth && h > 0 {
		viewportHeight = min(viewportHeight, even(h*even(opts.SDRViewportMaxWidth)/w))
	}
	return minPositive(height, viewportHeight)
}

func clientName(caps core.ClientCaps) string {
	if caps.Product != "" {
		return caps.Product
	}
	if caps.Platform != "" {
		return caps.Platform
	}
	return "client"
}

// issueContext groups the already-computed limits and flags collectIssues
// reads, so the helper stays pure without a long parameter list.
type issueContext struct {
	caps            core.ClientCaps
	heightCap       int
	sourceVideoKbps int
	bitrateReason   string
	burn            bool
	audioFilters    []string
}

// collectIssues lists, in order, what blocks keeping the video, the audio
// and the stream as they are.
func collectIssues(v, a, sub *core.StreamInfo, ctx issueContext, original bool) (videoIssues, audioIssues, otherIssues []string) {
	caps := ctx.caps
	if v != nil {
		identity := strings.ToLower(caps.Platform + " " + caps.Product + " " + caps.Device)
		// PAFF H.264 cannot be decoded by Chromium. The probe cannot
		// distinguish PAFF from MBAFF, so interlaced H.264 needs conversion
		// on the measured browser platforms (recorded PMS measurement, 2026-10-27).
		platform := strings.ToLower(caps.Platform)
		if v.Codec == "h264" && v.Interlaced && (platform == "chrome" || platform == "microsoft edge" || platform == "edge" || platform == "opera") {
			videoIssues = append(videoIssues, "interlaced H.264 requires deinterlacing for this browser")
		}
		product := strings.ToLower(caps.Product)
		browser := strings.Contains(product, "web") || strings.Contains(product, "chrome") || strings.Contains(product, "firefox") || strings.Contains(product, "safari") || strings.Contains(product, "edge")
		android := strings.Contains(identity, "android") || strings.Contains(identity, "google tv") || strings.Contains(identity, "shield") || strings.Contains(identity, "fire tv") || strings.Contains(identity, "firetv") || strings.Contains(identity, "fire os")
		if v.Codec == "hevc" && v.MalformedHEVC && android && !browser {
			videoIssues = append(videoIssues, "the video header is malformed for hardware decoders")
		}
		if len(caps.VideoCodecs) > 0 && !caps.SupportsVideo(v.Codec) {
			videoIssues = append(videoIssues, fmt.Sprintf("video codec %s not supported", v.Codec))
		}
		ownerDecoder := original && caps.OwnerPlayback.Video && caps.SupportsVideo(v.Codec)
		if profiles := caps.VideoProfiles[v.Codec]; len(profiles) > 0 && !ownerDecoder {
			supported := false
			for _, p := range profiles {
				if strings.EqualFold(p, v.Profile) {
					supported = true
				}
			}
			if !supported {
				videoIssues = append(videoIssues, fmt.Sprintf("video profile %s not supported", v.Profile))
			}
		}
		if level := caps.VideoLevels[v.Codec]; level > 0 && v.Level > level && !ownerDecoder {
			videoIssues = append(videoIssues, fmt.Sprintf("video level %d exceeds %d", v.Level, level))
		}
		if ctx.heightCap > 0 && v.Height > ctx.heightCap {
			reason := fmt.Sprintf("%dp exceeds %dp limit", v.Height, ctx.heightCap)
			if ctx.heightCap == caps.MaxHeight && caps.MaxHeightSource != "" {
				reason += " (" + caps.MaxHeightSource + ")"
			}
			videoIssues = append(videoIssues, reason)
		} else if h := caps.VideoMaxHeights[v.Codec]; h > 0 && v.Height > h {
			videoIssues = append(videoIssues, fmt.Sprintf("%dp exceeds the client's %dp %s decoder", v.Height, h, v.Codec))
		}
		if b := caps.VideoMaxBitrates[v.Codec]; b > 0 && ctx.sourceVideoKbps > b && !(original && caps.OwnerPlayback.Bitrate) {
			videoIssues = append(videoIssues, fmt.Sprintf("%d kbps exceeds the client's %d kbps %s decoder", ctx.sourceVideoKbps, b, v.Codec))
		}
		if r := rangeOK(v, caps, original); r != "" {
			videoIssues = append(videoIssues, r)
		}
	}
	audioIssues = audioDecodeIssues(a, caps, original)
	if a != nil && len(ctx.audioFilters) > 0 {
		audioIssues = append(audioIssues, "audio processing requested")
	}
	if ctx.bitrateReason != "" {
		otherIssues = append(otherIssues, ctx.bitrateReason)
	}
	if ctx.burn {
		otherIssues = append(otherIssues, fmt.Sprintf("%s subtitles must be burned in", sub.Codec))
	}
	return videoIssues, audioIssues, otherIssues
}

// AudioNeedsConversion checks decoder constraints when the delivery container
// is unknown. Decide also checks the selected delivery's muxer and profile.
func AudioNeedsConversion(a core.StreamInfo, caps core.ClientCaps) bool {
	return len(audioDecodeIssues(&a, caps, true)) > 0
}

func audioDecodeIssues(a *core.StreamInfo, caps core.ClientCaps, original bool) (issues []string) {
	if a != nil && ((len(caps.AudioCodecs) > 0 && !caps.SupportsAudio(a.Codec)) || (caps.ConvertSurroundAudio && core.IsSurroundAudioCodec(a.Codec))) {
		issues = append(issues, fmt.Sprintf("audio codec %s not supported", a.Codec))
	}
	if a != nil && !(original && caps.OwnerPlayback.SupportsAudio(a.Codec)) {
		for _, limit := range caps.AudioLimits {
			if limit.Codec != "" && limit.Codec != "*" && limit.Codec != a.Codec {
				continue
			}
			value := 0
			switch limit.Name {
			case "audio.channels":
				value = a.Channels
			case "audio.bitrate":
				value = a.BitrateKbps
			case "audio.samplingRate":
				value = a.SampleRate
			}
			if value > 0 && ((limit.Type == "upperBound" && value > limit.Value) || (limit.Type == "lowerBound" && value < limit.Value)) {
				issues = append(issues, fmt.Sprintf("%s violates %s %d", limit.Name, limit.Type, limit.Value))
			}
		}
	}
	return issues
}

type audioPlan struct {
	copy           bool
	codec          string
	channels, kbps int
	note           string
}

func (p audioPlan) apply(d *core.Decision, a *core.StreamInfo, caps core.ClientCaps) {
	d.AudioCopy, d.AudioCodec, d.AudioChannels = p.copy, p.codec, p.channels
	applyAudioLimits(d, a, caps)
}

func encodeAudioPlan(codec string, a *core.StreamInfo, caps core.ClientCaps, channels int) audioPlan {
	if channels == 0 {
		channels = targetAudioChannels(codec, a, caps)
	}
	d := core.Decision{AudioCodec: codec, AudioChannels: channels}
	applyAudioLimits(&d, a, caps)
	ch := decisionAudioChannels(d, a)
	kbps := encodedAudioKbps(d, a)
	note := fmt.Sprintf("audio %s %s -> %s %dch", a.Codec, channelLabel(a), codec, ch)
	if codec == "flac" && ch < a.Channels {
		switch {
		case ch < channels && caps.ConvertSurroundAudio && ch == 2:
			note += " (stereo requested)"
		case ch < channels:
			note += " (client channel limit)"
		case channels == 8 && a.Channels > channels:
			note += " (FLAC supports up to 8 channels)"
		}
	}
	return audioPlan{codec: codec, channels: ch, kbps: kbps, note: note}
}

// planAudio is shared by remux and transcode.
func planAudio(a *core.StreamInfo, caps core.ClientCaps, audioIssues []string, bitrateCap int, matroskaOut, segmented bool, lossyTarget string) audioPlan {
	if a == nil {
		return audioPlan{copy: true}
	}
	var plan audioPlan
	if lossyTarget != "" {
		plan = encodeAudioPlan(lossyTarget, a, caps, 0)
	} else if len(audioIssues) == 0 && (hlsAudioOK(a.Codec) || matroskaOut && matroskaAudioOK(a.Codec, segmented)) {
		plan = audioPlan{copy: true, codec: a.Codec, kbps: copiedAudioKbps(a)}
	} else {
		plan = encodeAudioPlan(audioTarget(caps, a), a, caps, 0)
		if len(audioIssues) == 0 {
			plan.note += " (not carried in this stream's container)"
		}
	}
	if bitrateCap > 0 && bitrateCap < 3000 && plan.kbps > bitrateCap/4 &&
		(caps.SupportsAudio("aac") || len(caps.AudioCodecs) == 0) {
		// Keep surround when AAC fits the existing audio share of the budget.
		plan = encodeAudioPlan("aac", a, caps, 0)
		if plan.kbps > bitrateCap/4 && plan.channels > 2 {
			plan = encodeAudioPlan("aac", a, caps, 2)
		}
		reason := "the bitrate limit"
		if caps.UploadBudgetCapKbps == bitrateCap {
			reason = core.UploadBudgetReason(bitrateCap)
		}
		if plan.channels == 2 {
			plan.note = "audio converted to stereo AAC to fit " + reason
		} else {
			plan.note = fmt.Sprintf("audio converted to %dch AAC to fit %s", plan.channels, reason)
		}
	}
	return plan
}

// segmentedAudioPlan applies audio constraints of the selected output container.
func segmentedAudioPlan(a *core.StreamInfo, caps core.ClientCaps, opts core.DecideOptions, sourceContainer, video string, plan audioPlan) audioPlan {
	if a != nil && caps.SegmentedSurroundOff && !caps.Download && opts.Protocol != core.ProtocolHTTP {
		// A converted track can still end up in the codec that stalled.
		// Keep affirmative owner codec overrides and retry with stereo AAC
		// when the selected output would otherwise repeat that surround path.
		refusedSurround := func(codec string) bool {
			return core.IsSurroundAudioCodec(codec) && !caps.OwnerPlayback.SupportsAudio(codec)
		}
		if refusedSurround(plan.codec) || (!plan.copy && plan.codec == "aac" && refusedSurround(a.Codec)) {
			fallback := encodeAudioPlan("aac", a, caps, min(a.Channels, 2))
			fallback.note += " (surround playback stalled on this device)"
			return fallback
		}
	}
	if opts.Protocol == core.ProtocolDASH && a != nil && !dashAudioOK(plan.codec) {
		return encodeAudioPlan(audioTarget(dashAudioCaps(caps), a), a, caps, 0)
	}
	out := outputContainer(caps, opts, video, plan.codec)
	if a != nil && a.Codec == "aac" && plan.copy && out == ContainerFMP4 && !caps.Download &&
		(opts.Protocol == "" || opts.Protocol == core.ProtocolHLS) && caps.Protocol == "vela" &&
		androidClient(caps) && caps.SupportsAudio("aac") &&
		(strings.EqualFold(a.Profile, "Main") || strings.EqualFold(a.CodecString, "mp4a.40.1")) {
		// Android can claim AAC support and still reject the Main object type.
		// Keep the video route and encode the selected audio to AAC-LC.
		return encodeAudioPlan("aac", a, caps, 0)
	}
	if a != nil && plan.codec == "mp3" && out == ContainerFMP4 && caps.SupportsAudio("aac") && !caps.Download &&
		(opts.Protocol == "" || opts.Protocol == core.ProtocolHLS) {
		// A client can support MP3 files but reject the mp4a.6b sample
		// entry in HLS. Plan AAC before building any quality rungs.
		return encodeAudioPlan("aac", a, caps, 0)
	}
	// An AAC program config emitted only at source start cannot be
	// retained by these muxers at an arbitrary seek point.
	needsConversion := out == ContainerMPEGTS || (out == ContainerFMP4 && sourceContainer == "mpegts")
	if a == nil || !a.AACProgramConfig || !plan.copy || caps.Download || opts.Protocol == core.ProtocolDASH || opts.Protocol == core.ProtocolHTTP || !needsConversion {
		return plan
	}
	plan = encodeAudioPlan(audioTarget(caps, a), a, caps, 0)
	plan.note += " for segmented playback"
	return plan
}

func dashAudioCaps(caps core.ClientCaps) core.ClientCaps {
	caps.AudioCodecs = slices.DeleteFunc(slices.Clone(caps.AudioCodecs), func(codec string) bool {
		return !dashAudioOK(codec)
	})
	return caps
}

func applyAudioLimits(d *core.Decision, a *core.StreamInfo, caps core.ClientCaps) {
	if d.AudioCopy || a == nil {
		return
	}
	if caps.ConvertSurroundAudio && decisionAudioChannels(*d, a) > 2 {
		d.AudioChannels = 2
	}
	if n := caps.TranscodeAACMaxChannels; d.AudioCodec == "aac" && n > 0 && n < decisionAudioChannels(*d, a) {
		d.AudioChannels = n
	}
	for _, limit := range caps.AudioLimits {
		if limit.Codec != "" && limit.Codec != "*" && limit.Codec != d.AudioCodec {
			continue
		}
		if limit.Name == "audio.channels" && limit.Type == "upperBound" && limit.Value < decisionAudioChannels(*d, a) {
			d.AudioChannels = limit.Value
		}
	}
	d.AudioBitrateKbps = constrainedAudioBitrate(d.AudioCodec, d.AudioBitrateKbps, caps.AudioLimits)
	d.AudioSampleRate = constrainedAudioRate(d.AudioCodec, d.AudioSampleRate, caps.AudioLimits)
}

func constrainedAudioBitrate(codec string, kbps int, limits []core.AudioLimit) int {
	for _, limit := range limits {
		if limit.Name == "audio.bitrate" && limit.Type == "upperBound" &&
			(limit.Codec == "" || limit.Codec == "*" || limit.Codec == codec) && (kbps == 0 || limit.Value < kbps) {
			kbps = limit.Value
		}
	}
	return kbps
}

// BurnsSubtitle reports whether Decide burns sub into the video. Text
// subtitles remain sidecars, including legacy burn requests, unless the
// client cannot draw a soft text track here (BurnTextSubtitles); an image
// subtitle is burned when asked or when the client cannot draw it.
func BurnsSubtitle(sub core.StreamInfo, caps core.ClientCaps, opts core.DecideOptions) bool {
	// Legacy callers ask whether an original-file player needs burn-in
	// before the output is negotiated.
	return ResolveSubtitleDelivery(sub, caps, SubtitleTarget{
		Original: opts.DirectPlay || !UsesVelaImageSubtitleDelivery(caps, sub.Codec),
		Burn:     opts.BurnSubtitles, BurnText: opts.BurnTextSubtitles,
	}) == SubtitleBurn
}

// UsesVelaImageSubtitleDelivery identifies bitmap formats that need a Vela
// delivery decision. Older clients negotiate embedded playback for any bitmap
// format, while window-aware clients use this decision for PGS and VobSub.
func UsesVelaImageSubtitleDelivery(caps core.ClientCaps, codec string) bool {
	return caps.Protocol == "vela" && IsImageSubtitle(codec) &&
		(!caps.ImageSubtitleWindowsExplicit || core.ImageSubtitleWindowFormat(codec) != "")
}

// httpAudioContainer chooses an audio-only progressive HTTP container that
// carries audioCodec and respects explicit candidate containers when given.
func httpAudioContainer(caps core.ClientCaps, audioCodec string) string {
	codec := strings.ToLower(strings.TrimSpace(audioCodec))
	for _, list := range [][]string{caps.HLSContainers, caps.Containers} {
		for _, raw := range list {
			c := normalizeHTTPAudioContainer(raw)
			if c != "" && audioCodecFitsHTTPContainer(c, codec) {
				return c
			}
		}
	}
	return defaultHTTPAudioContainer(codec)
}

func normalizeHTTPAudioContainer(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "mp3":
		return "mp3"
	case "aac", "adts":
		return "aac"
	case "mp4", "m4a", "m4b", "fmp4":
		return "mp4"
	case "ogg", "oga":
		return "ogg"
	case "opus":
		return "opus"
	case "webm", "weba":
		return "webm"
	case "flac":
		return "flac"
	case "wav":
		return "wav"
	case "ts", "mpegts":
		return ContainerMPEGTS
	case "mkv", "matroska", "mka":
		return ContainerMatroska
	}
	return ""
}

func defaultHTTPAudioContainer(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "mp3":
		return "mp3"
	case "opus":
		return "ogg"
	case "vorbis":
		return "ogg"
	case "flac":
		return "flac"
	case "pcm_s16le", "pcm_s24le", "pcm_f32le", "wav":
		return "wav"
	case "aac", "alac", "ac3", "eac3":
		return "mp4"
	default:
		return "mp4"
	}
}

func audioCodecFitsHTTPContainer(container, codec string) bool {
	c := normalizeHTTPAudioContainer(container)
	k := strings.ToLower(strings.TrimSpace(codec))
	if c == "" || k == "" {
		return false
	}
	switch c {
	case "mp3":
		return k == "mp3"
	case "aac":
		return k == "aac"
	case "mp4":
		return k == "aac" || k == "mp3" || k == "ac3" || k == "eac3" || k == "alac" || k == "flac" || k == "opus"
	case "ogg":
		return k == "opus" || k == "vorbis" || k == "flac"
	case "opus":
		return k == "opus"
	case "webm":
		return k == "opus" || k == "vorbis"
	case "flac":
		return k == "flac"
	case "wav":
		return strings.HasPrefix(k, "pcm") || k == "wav"
	case ContainerMPEGTS:
		return hlsAudioOK(k)
	case ContainerMatroska:
		return matroskaAudioOK(k, false)
	}
	return false
}

func httpVideoContainer(target string) string {
	switch target {
	case ContainerFMP4, ContainerMPEGTS:
		return target
	default:
		return ContainerMatroska
	}
}

func outputContainer(caps core.ClientCaps, opts core.DecideOptions, videoCodec, audioCodec string) string {
	if opts.Protocol == core.ProtocolDASH {
		return ContainerFMP4
	}
	if opts.Protocol == core.ProtocolHTTP {
		if videoCodec == "" {
			return httpAudioContainer(caps, audioCodec)
		}
		return httpVideoContainer(opts.HTTPContainer)
	}
	return HLSContainer(caps, videoCodec, audioCodec)
}

// Decide chooses direct play, remux into HLS, or full transcode, in that
// order of preference, and explains why in Decision.Reason.
func Decide(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions, pol Policy) core.Decision {
	return decide(info, caps, opts, pol, "")
}

func decide(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions, pol Policy, sdrCodec string) core.Decision {
	if sub := pickSubtitle(info, opts.SubtitleStream); sub != nil &&
		ResolveSubtitleDelivery(*sub, caps, subtitleTarget(info, opts, "", true)) == SubtitleImageWindow {
		opts.SubtitleStream = -1
	}
	v := info.Video()
	a := pickAudio(info, opts.AudioStream)
	sourceKbps, sourceVideo := sourceRates(info, v)
	sub := pickSubtitle(info, opts.SubtitleStream)

	d := core.Decision{AudioStream: -1, SubtitleStream: -1, AndroidMatroskaHLS: AndroidMatroskaHLS(caps)}
	if a != nil {
		d.AudioStream = a.Index
	}
	if sub != nil {
		d.SubtitleStream = sub.Index
	}

	remoteCap := 0
	if caps.Remote {
		remoteCap = pol.RemoteMaxBitrateKbps
	}
	d.BitrateLimit = playbackBitrateLimit(sourceKbps, caps, opts, remoteCap)
	bitrateCap := d.BitrateLimit.Kbps
	if remoteCap > 0 && remoteCap == bitrateCap {
		caps.QualityRuleMaxBitrateKbps = remoteCap
	}
	heightCap := minPositive(caps.MaxHeight, opts.MaxHeight, SDROutputHeightLimit(v, opts, false))
	displayWidth, displayHeight := displaySize(v)
	if opts.MaxWidth > 0 && displayWidth > opts.MaxWidth && displayHeight > 0 {
		heightCap = minPositive(heightCap, max(2, even(displayHeight*even(opts.MaxWidth)/displayWidth)))
	}
	burn := sub != nil && ResolveSubtitleDelivery(*sub, caps, subtitleTarget(info, opts, "", true)) == SubtitleBurn
	if a != nil && len(opts.AudioFilters) > 0 {
		d.AudioFilters = append([]string(nil), opts.AudioFilters...)
	}

	bitrateReason := ""
	if d.BitrateLimit.RejectsOriginal {
		bitrateReason = caps.BitrateLimitReason(sourceKbps, bitrateCap)
	}
	// What blocks keeping the video and audio as they are.
	videoIssues, audioIssues, otherIssues := collectIssues(v, a, sub, issueContext{
		caps: caps, heightCap: heightCap, sourceVideoKbps: sourceVideo, bitrateReason: bitrateReason, burn: burn, audioFilters: d.AudioFilters,
	}, opts.DirectPlay)
	widthIssue := ""
	if v != nil && opts.MaxWidth > 0 && max(v.Width, displayWidth) > opts.MaxWidth {
		widthIssue = fmt.Sprintf("video width exceeds the %d pixel limit", opts.MaxWidth)
		videoIssues = append(videoIssues, widthIssue)
	}
	containerOK := len(caps.Containers) == 0 || caps.SupportsContainer(info.Container)
	name := clientName(caps)

	// Plex's native tvOS player, and its iOS player on Matroska output,
	// can accept profile 8.1 in a decision and fail to open it. Profile 7
	// additionally carries Blu-ray enhancement data these players cannot use.
	// An owner override or a stalled start can also ask for the base only.
	// Explicitly deliver the compatible HDR10 base at its original
	// resolution through a copy-only mux.
	hdr10BaseWhy := hdr10BaseReason(v, caps, opts)
	hdr10Base := hdr10BaseWhy != ""
	convertDV := pol.DolbyVisionConversion && !opts.DisableDolbyVisionConversion && canConvertDV81(v, caps, opts)

	// 1. Direct play. Hold a compatible base-layer original in reserve
	// while trying an 8.1 remux. A segmented decoder or transport limit
	// can rule out the remux after the original has passed its own checks.
	directOK := opts.DirectPlay && !(a != nil && opts.ForceAudioEncode) && !hdr10Base && containerOK && len(videoIssues) == 0 && len(audioIssues) == 0 && len(otherIssues) == 0
	direct := func() core.Decision {
		d.Kind = core.DecisionDirectPlay
		d.VideoCopy, d.AudioCopy = !info.AudioOnly(), true
		d.Container = info.Container
		d.BitrateKbps = sourceKbps
		if v != nil {
			d.VideoCodec = v.Codec
			d.MaxHeight = v.Height
		}
		if a != nil {
			d.AudioCodec = a.Codec
		}
		d.Reason = fmt.Sprintf("direct play: %s supports %s", name, describeSource(info, v, a))
		if v != nil && v.DolbyVision && !supportsDVStream(caps, v, true) {
			if base, ok := dvBaseLayer(v); ok {
				d.Reason += "; using compatible " + base + " base layer"
			}
		}
		if sub != nil && !IsImageSubtitle(sub.Codec) {
			d.Reason += "; text subtitles served separately"
		}
		return d
	}
	preferInterleaveRemux := opts.PreferMP4InterleaveRemux && info.PoorlyInterleaved && opts.DirectStream && v != nil && a != nil
	if directOK && !convertDV && !preferInterleaveRemux {
		return direct()
	}

	// File decoding support is not necessarily the segmented player's output
	// contract. Apply an explicit output target only after direct play was
	// ruled out, so a valid direct-play video or soundtrack is never converted for it.
	if len(caps.TranscodeVideoCodecs) > 0 {
		caps.VideoCodecs = caps.TranscodeVideoCodecs
	}
	if convertDV || len(caps.TranscodeVideoCodecs) > 0 || (opts.DirectPlay && v != nil && v.DolbyVisionProfile == 7 && velaAndroidTVDeclaresDV7(caps)) {
		video, videoCaps := v, caps
		if convertDV {
			output := OutputDV81(v)
			video = &output
			videoCaps.DVProfiles = []int{8}
		}
		videoIssues, _, _ = collectIssues(video, a, sub, issueContext{
			caps: videoCaps, heightCap: heightCap, sourceVideoKbps: sourceVideo, burn: burn, audioFilters: d.AudioFilters,
		}, false)
		if widthIssue != "" {
			videoIssues = append(videoIssues, widthIssue)
		}
	}
	if len(caps.TranscodeAudioCodecs) > 0 {
		caps.AudioCodecs = caps.TranscodeAudioCodecs
	}
	if len(caps.TranscodeAudioCodecs) > 0 || (opts.DirectPlay && a != nil && caps.OwnerPlayback.SupportsAudio(a.Codec)) {
		_, audioIssues, _ = collectIssues(v, a, sub, issueContext{
			caps: caps, heightCap: heightCap, burn: burn, audioFilters: d.AudioFilters,
		}, false)
	}
	if a != nil && opts.ForceAudioEncode {
		audioIssues = append(audioIssues, "audio must be encoded to match the output profile")
	}
	hls := opts.Protocol == "" || opts.Protocol == core.ProtocolHLS
	// Vela prefers lossy audio for streaming. Other clients can copy a
	// compatible track when their decoder and output container support it.
	preferLossy := caps.Protocol == "vela" && !caps.Download && !opts.PreserveLosslessAudio && losslessAudio(a)

	// Audio-only items (music tracks, audiobooks, podcasts): never invent a
	// video codec, resolution, or video bitrate. Respect bitrate caps, audio
	// limits, and both progressive HTTP and HLS audio containers.
	if v == nil && a != nil {
		var why []string
		if !opts.DirectPlay {
			why = append(why, directPlayDisabledReason(opts))
		}
		if !containerOK {
			why = append(why, fmt.Sprintf("container %s not supported", info.Container))
		}
		why = append(why, audioIssues...)
		why = append(why, otherIssues...)

		var audioCodec string
		if hls && preferLossy {
			audioCodec = lossyAudioTarget(caps, a)
		}
		srcKbps := deliveryRates(info, core.Decision{AudioStream: a.Index, AudioCopy: true}).total
		canCopy := audioCodec == "" && opts.DirectStream && len(audioIssues) == 0 && (bitrateCap == 0 || srcKbps <= bitrateCap)
		if canCopy {
			candContainer := outputContainer(caps, opts, "", a.Codec)
			if opts.Protocol == core.ProtocolHTTP {
				canCopy = audioCodecFitsHTTPContainer(candContainer, a.Codec) &&
					!(candContainer == ContainerMatroska && a.Codec == "aac" && (info.Container == "mpegts" || info.Container == "hls" || info.Container == "aac"))
			} else if opts.Protocol == core.ProtocolDASH {
				canCopy = dashAudioOK(a.Codec)
			} else {
				canCopy = hlsAudioOK(a.Codec) || (candContainer == ContainerMatroska && matroskaAudioOK(a.Codec, !caps.Download))
			}
			if canCopy {
				d.Kind = core.DecisionRemux
				d.VideoCopy = false
				d.AudioCopy = true
				d.AudioCodec = a.Codec
				d.Container = candContainer
				d.BitrateKbps = srcKbps
				parts := []string{fmt.Sprintf("audio remux (%s)", d.Container)}
				if len(why) > 0 {
					parts = append(parts, strings.Join(why, ", "))
				}
				parts = append(parts, fmt.Sprintf("audio %s copied", a.Codec))
				d.Reason = strings.Join(parts, "; ")
				return d
			}
		}

		if audioCodec == "" {
			audioCodec = audioOnlyTarget(caps, opts, a)
		}
		audio := encodeAudioPlan(audioCodec, a, caps, 0)
		if opts.Protocol == core.ProtocolDASH {
			audio = segmentedAudioPlan(a, caps, opts, info.Container, "", audio)
		}
		ch := audio.channels
		d.Kind = core.DecisionTranscode
		d.VideoCopy = false
		audio.apply(&d, a, caps)
		if bitrateCap > 0 && (d.AudioBitrateKbps == 0 || bitrateCap < d.AudioBitrateKbps) {
			capKbps := bitrateCap
			if capKbps < 32 {
				capKbps = 32
			}
			d.AudioBitrateKbps = capKbps
		}
		audioKbps := encodedAudioKbps(d, a)
		d.Container = outputContainer(caps, opts, "", d.AudioCodec)
		d.BitrateKbps = audioKbps
		parts := []string{fmt.Sprintf("audio transcode (%s)", d.Container)}
		if len(why) > 0 {
			parts = append(parts, strings.Join(why, ", "))
		}
		parts = append(parts, fmt.Sprintf("audio %s %s -> %s %dch %d kbps", a.Codec, channelLabel(a), d.AudioCodec, ch, audioKbps))
		d.Reason = strings.Join(parts, "; ")
		return d
	}
	// Roku supports AV1 files and DASH, but its HLS player cannot copy AV1.
	if v != nil && (opts.Protocol == "" || opts.Protocol == core.ProtocolHLS) && rokuRejectsHLSVideo(caps, v.Codec) {
		videoIssues = append(videoIssues, "Roku HLS does not support AV1")
	}
	// Segmented Matroska cannot copy TrueHD/MLP. A streaming target can
	// advertise DTS without a playable decoder or passthrough path. Some
	// players also stall on other audio their streaming target lists:
	// Plex for Android phones on copied E-AC-3, Google TV sticks on DTS
	// (clientreg segmented-audio), or any client after a remembered stall.
	// Progressive Matroska and downloads keep the file's audio.
	if a != nil && opts.Protocol != core.ProtocolHTTP && !caps.Download && segmentedAudioRefused(caps, a.Codec) {
		flagged := len(caps.AudioCodecs) > 0 && !caps.SupportsAudio(a.Codec)
		refused := func(c string) bool { return segmentedAudioRefused(caps, c) }
		caps.AudioCodecs = slices.DeleteFunc(slices.Clone(caps.AudioCodecs), refused)
		if !flagged {
			audioIssues = append(audioIssues, fmt.Sprintf("audio codec %s is not copied into this client's streams", a.Codec))
		}
	}
	// Native tvOS accepts MP3 files but rejects MP3 in our TS/fMP4 HLS
	// output (AVPlayer -11848). Preserve direct play and other clients.
	if a != nil && a.Codec == "mp3" && outputContainer(caps, opts, "h264", a.Codec) != ContainerMatroska &&
		clientreg.HasQuirk(clientreg.Identity{Product: caps.Product, Platform: caps.Platform, Device: caps.Device, Version: caps.Version}, "plex-appletv-hls-mp3-to-aac") {
		audioIssues = append(audioIssues, "native Apple TV HLS requires MP3 audio conversion")
	}
	// A nonseekable Matroska header cannot acquire AAC AudioSpecificConfig
	// from later ADTS packets, even with aac_adtstoasc. Convert that track
	// so the encoder supplies the header before streamed output starts
	// (recorded measurement, Plex Desktop/ADTS AAC, 2026-10-27).
	if a != nil && a.Codec == "aac" && (info.Container == "mpegts" || info.Container == "hls") && outputContainer(caps, opts, "h264", "aac") == ContainerMatroska {
		audioIssues = append(audioIssues, "ADTS AAC requires conversion for streamed Matroska")
	}

	var why []string
	if hdr10Base && !convertDV {
		why = append(why, hdr10BaseWhy)
	}
	if !opts.DirectPlay {
		why = append(why, directPlayDisabledReason(opts))
	}
	if !containerOK {
		why = append(why, fmt.Sprintf("container %s not supported", info.Container))
	}
	why = append(why, videoIssues...)
	why = append(why, audioIssues...)
	why = append(why, otherIssues...)

	// Run the same audio planner against the mux selected by each
	// candidate: copying the source video and encoding it can select
	// different containers.
	planOutputAudio := func(videoCodec string, encodeVideo bool) audioPlan {
		matroskaOut := a != nil && outputContainer(caps, opts, videoCodec, a.Codec) == ContainerMatroska
		var lossyTarget string
		if preferLossy && (encodeVideo || hls) {
			lossyTarget = lossyAudioTarget(caps, a)
		}
		plan := planAudio(a, caps, audioIssues, bitrateCap, matroskaOut, opts.Protocol != core.ProtocolHTTP && !caps.Download, lossyTarget)
		return segmentedAudioPlan(a, caps, opts, info.Container, videoCodec, plan)
	}
	videoCopyable := v == nil || (!caps.EffectiveAlwaysEncodeVideo() && len(videoIssues) == 0 && hlsVideoOK(v.Codec))
	copyVideo := ""
	if v != nil {
		copyVideo = v.Codec
	}
	remuxAudio := planOutputAudio(copyVideo, false)
	copyContainer := outputContainer(caps, opts, copyVideo, remuxAudio.codec)
	keepDV81 := hdr10Base && hls && copyContainer == ContainerFMP4 && CanCopyDV81InFMP4HLS(v, caps)
	stripDV := !keepDV81 && (hdr10Base || (hasHDR10Base(v, caps) && (!supportsDVStream(caps, v, false) || (androidClient(caps) && v.DolbyVisionProfile == 7))))
	if hls && !caps.Download && copyContainer == ContainerMatroska && inBandMP4HEVC(info.Container, v) && sub == nil {
		copyContainer = inBandHEVCHLSContainer(caps, v, remuxAudio.codec, stripDV, convertDV)
	}
	burn = sub != nil && ResolveSubtitleDelivery(*sub, caps, subtitleTarget(info, opts, copyContainer, false)) == SubtitleBurn
	remux := d
	remux.VideoCopy = true
	remuxAudio.apply(&remux, a, caps)
	remuxKbps := deliveryRates(info, remux).total
	if hls && !caps.Download && copyContainer == ContainerMatroska && videoCopyable && !burn &&
		caps.MatroskaHLSLimitEAC3To51 && remuxAudio.copy && a != nil && a.Codec == "eac3" && a.Channels > 6 &&
		!caps.OwnerPlayback.SupportsAudio(a.Codec) {
		// Use the planner's normal Dolby preference and channel limits. Offer
		// the conversion only if it can retain 5.1 and still copy the picture.
		codec := audioTarget(caps, a)
		if codec == "eac3" || codec == "ac3" {
			surround := encodeAudioPlan(codec, a, caps, 0)
			kbps := remuxKbps - remuxAudio.kbps + surround.kbps
			if surround.channels == 6 && (bitrateCap == 0 || kbps <= bitrateCap) {
				remuxAudio, remuxKbps = surround, kbps
			}
		}
	}
	interleaveCopy := preferInterleaveRemux && remuxAudio.copy && !stripDV && !convertDV
	if opts.DirectStream && videoCopyable && !burn && (bitrateCap == 0 || remuxKbps <= bitrateCap) &&
		(!directOK || !preferInterleaveRemux || interleaveCopy || convertDV) {
		d.Kind = core.DecisionRemux
		d.VideoCopy = true
		// A client without this profile direct-plays the compatible base
		// layer (above). Once Ether copies the stream anyway, deliver a real
		// base-only stream: keeping the configuration and RPUs makes some
		// players pick a Dolby Vision decoder for an HDR10 fallback (#328).
		d.Container = copyContainer
		d.ConvertDolbyVision = convertDV && d.Container == ContainerFMP4
		d.StripDolbyVision = !d.ConvertDolbyVision && stripDV
		if keepDV81 {
			why = why[1:] // Drop the HDR10-base reason for this fMP4 copy.
		}
		if d.StripDolbyVision && !hdr10Base {
			why = append([]string{fmt.Sprintf("client lacks Dolby Vision profile %d: delivering its HDR10 base layer", v.DolbyVisionProfile)}, why...)
		}
		remuxAudio.apply(&d, a, caps)
		if v != nil {
			d.VideoCodec = v.Codec
			d.MaxHeight = v.Height
		}
		d.BitrateKbps = remuxKbps
		parts := []string{fmt.Sprintf("remux to HLS (%s)", d.Container)}
		if interleaveCopy {
			parts = append(parts, core.MP4InterleaveRemuxReason)
		}
		if !d.ConvertDolbyVision && v != nil && v.DolbyVision && !supportsDVStream(caps, v, false) {
			if base, ok := dvBaseLayer(v); ok {
				parts = append(parts, "using compatible "+base+" base layer")
			}
		}
		if len(why) > 0 {
			parts = append(parts, strings.Join(why, ", "))
		}
		if v != nil {
			parts = append(parts, fmt.Sprintf("video %s copied", v.Codec))
		}
		if remuxAudio.note != "" {
			parts = append(parts, remuxAudio.note)
		} else if a != nil {
			parts = append(parts, fmt.Sprintf("audio %s copied", a.Codec))
		}
		d.Reason = strings.Join(parts, "; ")
		return d
	}
	if directOK {
		return direct()
	}
	if !opts.DirectStream && !(opts.ServerHLS && caps.EffectiveAlwaysEncodeVideo()) {
		why = append(why, "direct stream not allowed by client")
	} else if v != nil && caps.EffectiveAlwaysEncodeVideo() {
		why = append(why, "app compatibility override requires video encoding")
	} else if videoCopyable && !burn && bitrateCap > 0 && sourceKbps <= bitrateCap && remuxKbps > bitrateCap {
		why = append(why, caps.BitrateLimitReason(remuxKbps, bitrateCap))
	} else if v != nil && len(videoIssues) == 0 && !hlsVideoOK(v.Codec) {
		why = append(why, fmt.Sprintf("video codec %s cannot be carried in HLS", v.Codec))
	}

	// 3. Full transcode.
	d.Kind = core.DecisionTranscode

	srcH := 1080
	srcRange := rangeSDR
	if v != nil {
		if v.Height > 0 {
			srcH = v.Height
		}
		srcRange = dynamicRange(v)
	}
	keepHDR := false
	if sdrCodec == "" && v != nil && isHDR(v) && caps.HDR10 && pol.HEVCEncoder && (caps.SupportsVideo("hevc") || len(caps.VideoCodecs) == 0) {
		switch srcRange {
		case rangeHDR10, rangeHLG:
			keepHDR = true
		case rangeDV:
			if base, ok := dvBaseLayer(v); ok && base != rangeSDR {
				keepHDR = true
			}
		}
	}
	d.ToneMap = v != nil && encodedRange(v) != rangeSDR && !keepHDR
	heightCap = minPositive(heightCap, opts.ScreenMaxHeight, opts.EncodeMaxHeight)
	if w, h := displaySize(v); opts.EncodeMaxWidth > 0 && even(w) > opts.EncodeMaxWidth && h > 0 {
		heightCap = minPositive(heightCap, max(2, even(h*even(opts.EncodeMaxWidth)/w)))
	}
	codecHeight := minPositive(heightCap, srcH)
	if d.ToneMap {
		heightCap = minPositive(heightCap, SDROutputHeightLimit(v, opts, true))
		bitrateCap = minPositive(bitrateCap, opts.ToneMapMaxBitrateKbps)
	}
	// A re-encode drops DV RPUs and enhancement layers: kept HDR is the base
	// layer's HDR10/HLG.

	codec := "h264"
	supportsH264 := caps.SupportsVideo("h264") || len(caps.VideoCodecs) == 0
	supportsHEVC := caps.SupportsVideo("hevc") || len(caps.VideoCodecs) == 0
	switch {
	case keepHDR:
		codec = "hevc"
	case !supportsH264 && supportsHEVC && pol.HEVCEncoder:
		codec = "hevc"
	case supportsHEVC && pol.HEVCHardware && codecHeight > 1080:
		codec = "hevc"
	}

	// Explicit protocol targets retain their declared preference order.
	for _, preferred := range caps.TranscodeVideoCodecs {
		if preferred == "h264" && supportsH264 && !keepHDR || preferred == "hevc" && supportsHEVC && pol.HEVCEncoder {
			codec = preferred
			break
		}
	}

	if sdrCodec != "" {
		codec = sdrCodec
		d.VAAPISDRFallback = true
	}

	// A per-decoder bound limits only the output codec it names.
	if limit := caps.VideoMaxHeights[codec]; limit > 0 && limit < minPositive(heightCap, srcH) {
		why = append(why, fmt.Sprintf("%dp exceeds the client's %dp %s decoder", srcH, limit, codec))
		heightCap = limit
	}

	audio := planOutputAudio(codec, true)
	if a != nil && bitrateCap > 0 && audio.kbps > bitrateCap-minRungVideoKbps && audio.copy {
		audio = encodeAudioPlan(audioTarget(caps, a), a, caps, 0)
		audio = segmentedAudioPlan(a, caps, opts, info.Container, codec, audio)
	}
	audio.apply(&d, a, caps)
	if !d.AudioCopy && bitrateCap > 0 && audio.kbps > bitrateCap-minRungVideoKbps &&
		(d.AudioCodec == "aac" || d.AudioCodec == "opus" || d.AudioCodec == "mp3") {
		d.AudioBitrateKbps = min(audio.kbps, max(32, bitrateCap-minRungVideoKbps))
	}
	audioKbps := decisionAudioKbps(info, d)

	videoBudget := 0
	if bitrateCap > 0 {
		videoBudget = max(minRungVideoKbps, bitrateCap-audioKbps)
	}
	if codecBitrateCap := caps.VideoMaxBitrates[codec]; codecBitrateCap > 0 {
		videoBudget = minPositive(videoBudget, codecBitrateCap)
	}
	height := srcH
	if heightCap > 0 && heightCap < height {
		height = heightCap
	}
	if videoBudget > 0 {
		if lh := heightForBitrate(videoBudget, codec); lh < height {
			height = lh
		}
	}
	videoKbps := bitrateCeiling(height, codec)
	if videoBudget > 0 && videoBudget < videoKbps {
		videoKbps = videoBudget
	}
	// When the source exceeds the cap, the output budget already reduces its
	// total bitrate. A low track bitrate (e.g. stale Matroska statistics)
	// must not shrink the target after the budget has selected a height.
	if height == srcH && (bitrateCap == 0 || sourceKbps <= bitrateCap) &&
		(caps.VideoMaxBitrates[codec] == 0 || sourceVideo <= caps.VideoMaxBitrates[codec]) {
		if src := sourceVideo; src > 0 {
			if v != nil && v.Codec != codec {
				src = src * 3 / 2
			}
			videoKbps = min(videoKbps, max(src, bitrateFloor(height, codec)))
		}
	}
	d.VideoCodec = codec
	d.MaxHeight = height
	d.BitrateKbps = videoKbps + audioKbps
	if bitrateCap > 0 && d.BitrateKbps > bitrateCap {
		why = append(why, minimumBitrateReason(d.BitrateKbps))
	}
	d.Container = outputContainer(caps, opts, codec, audio.codec)
	d.BurnSubtitles = sub != nil && ResolveSubtitleDelivery(*sub, caps, subtitleTarget(info, opts, d.Container, false)) == SubtitleBurn

	parts := []string{"transcode"}
	if len(why) > 0 {
		parts = append(parts, strings.Join(why, ", "))
	}
	parts = append(parts, fmt.Sprintf("video -> %s %dp %d kbps", codec, height, videoKbps))
	if d.ToneMap {
		parts = append(parts, fmt.Sprintf("tone-mapping %s to SDR", hdrLabel(v)))
		if opts.ToneMapMaxHeight > 0 || opts.ToneMapMaxBitrateKbps > 0 {
			parts = append(parts, clientToneMapLimitReason)
		}
	} else if keepHDR {
		parts = append(parts, "keeping HDR")
	}
	if d.BurnSubtitles {
		parts = append(parts, fmt.Sprintf("burning in %s subtitles", sub.Codec))
	}
	if audio.note != "" {
		parts = append(parts, audio.note)
	} else if a != nil {
		parts = append(parts, fmt.Sprintf("audio %s copied", a.Codec))
	}
	d.Reason = strings.Join(parts, "; ")
	return d
}

func inBandHEVCHLSContainer(caps core.ClientCaps, video *core.StreamInfo, audio string, stripDV, convertDV bool) string {
	googleTV := caps.Protocol == "plex" && strings.Contains(strings.ToLower(caps.Device+" "+caps.DeviceName+" "+caps.Platform+" "+caps.Product), "google tv")
	for _, target := range caps.HLSContainers {
		switch target {
		case ContainerFMP4, "mp4", "m4s":
			if googleTV && (audio == "" || hlsAudioOK(audio)) {
				return ContainerFMP4
			}
		case ContainerMPEGTS, "ts":
			if !convertDV && (googleTV && !video.DolbyVision || stripDV && (googleTV || !video.HEVCParameterSets)) &&
				(audio == "" || hlsAudioOK(audio) && segmentContainer("", audio) == ContainerMPEGTS) {
				return ContainerMPEGTS
			}
		}
	}
	return ContainerMatroska
}

func directPlayDisabledReason(opts core.DecideOptions) string {
	if opts.ServerHLS {
		return "Ether chose HLS delivery"
	}
	return "direct play not allowed by client"
}

func channelLabel(a *core.StreamInfo) string {
	if a.ChannelLayout != "" {
		return a.ChannelLayout
	}
	if a.Channels > 0 {
		return fmt.Sprintf("%dch", a.Channels)
	}
	return ""
}

func describeSource(info core.MediaInfo, v, a *core.StreamInfo) string {
	parts := []string{info.Container}
	if v != nil {
		s := v.Codec
		if isHDR(v) {
			s += " " + hdrLabel(v)
		}
		parts = append(parts, s)
	}
	if a != nil {
		parts = append(parts, a.Codec)
	}
	return strings.Join(parts, "/")
}

// hdr10BaseReason explains why a Dolby Vision copy carries only its HDR10
// base layer, or returns "" to keep the stream as it is. Unsupported DV
// profiles require an actual base-only output, not an unchanged copy whose
// configuration still selects a DV decoder. The player quirks
// are not hardware certifications or blanket HEVC/HDR limits; the client
// matches are the registry quirks plex-appletv-hdr10-base (native Plex on
// tvOS, any output) and plex-ios-hdr10-base (native Plex on iOS/iPadOS,
// Matroska output: the player that also takes Matroska HLS segments).
// Both accept a profile 7 or 8.1 decision and then never render it. Plex
// for iOS on fMP4 HLS keeps Dolby Vision with dvh1 signalling.
// caps.DolbyVisionBaseOnly is an owner override or a stalled-start fallback.
func hdr10BaseReason(v *core.StreamInfo, caps core.ClientCaps, opts core.DecideOptions) string {
	if !hasHDR10Base(v, caps) {
		return ""
	}
	if v.DolbyVisionProfile == 8 && v.DolbyVisionCompatibilityID == 6 {
		return "Dolby Vision profile 8 carries Blu-ray signaling: delivering its HDR10 base layer"
	}
	if opts.DirectPlay && caps.DolbyVision && !caps.DolbyVisionBaseOnly &&
		(caps.OwnerPlayback.DV || caps.OwnerPlayback.DVProfiles) && supportsDVStream(caps, v, true) {
		return ""
	}
	id := clientreg.Identity{Product: caps.Product, Platform: caps.Platform, Device: caps.Device, Version: caps.Version}
	switch {
	case caps.Protocol == "vela" && v.DolbyVisionProfile == 7 && caps.OwnerPlayback.DVProfiles && !slices.Contains(caps.DVProfiles, 7),
		caps.Protocol == "vela" && v.DolbyVisionProfile == 8 && v.DolbyVisionCompatibilityID == 1 && !supportsDVStream(caps, v, opts.DirectPlay),
		!supportsDVStream(caps, v, opts.DirectPlay) && (androidClient(caps) || len(caps.DVProfileVariants) > 0):
		// Android may select an unsupported decoder (#328). Vela can also
		// use the HDR10 base of 8.1 when the client lacks support for it.
		// Profile 7 original runtime admission also considers the registry
		// and the player's local conversion declaration.
		return fmt.Sprintf("client lacks Dolby Vision profile %d: delivering its HDR10 base layer", v.DolbyVisionProfile)
	case clientreg.HasQuirk(id, "plex-appletv-hdr10-base"):
		return fmt.Sprintf("native Plex Apple TV compatibility: Dolby Vision profile %d uses its HDR10 base layer", v.DolbyVisionProfile)
	case clientreg.HasQuirk(id, "plex-ios-hdr10-base") && outputContainer(caps, opts, v.Codec, "") == ContainerMatroska:
		return fmt.Sprintf("native Plex iOS compatibility: Dolby Vision profile %d in Matroska uses its HDR10 base layer", v.DolbyVisionProfile)
	case caps.DolbyVisionBaseOnly || (caps.DVProfilesExplicit && len(caps.DVProfiles) == 0):
		return fmt.Sprintf("Dolby Vision off for this client: profile %d uses its HDR10 base layer", v.DolbyVisionProfile)
	}
	return ""
}

// CanCopyDV81InFMP4HLS reports whether the client and source support
// preserving Dolby Vision 8.1 when copying video into fMP4 HLS.
func CanCopyDV81InFMP4HLS(v *core.StreamInfo, caps core.ClientCaps) bool {
	return caps.DV81FMP4HLS && !caps.Download && !caps.DolbyVisionBaseOnly && !caps.ExplicitNoHDR && !caps.DV81Unsupported &&
		!caps.OwnerPlayback.DV && !caps.OwnerPlayback.DVProfiles &&
		hasHDR10Base(v, caps) &&
		v.DolbyVisionProfile == 8 && v.DolbyVisionCompatibilityID == 1 &&
		v.DolbyVisionLevel > 0 && v.DolbyVisionLevel <= 63 &&
		(v.DolbyVisionRPUPresent == nil || *v.DolbyVisionRPUPresent) &&
		supportsDVStream(caps, v, false)
}

// DirectPlayDolbyVisionRejection reports why a client cannot direct-play the
// original file of a Dolby Vision video stream unchanged, or "" when allowed.
// It applies the same rules as Decide: profiles with no compatible base layer
// (such as profile 5) and streams that must deliver only their HDR10 base
// layer (owner Dolby Vision off, explicit empty DV profile list, Android
// without the profile, or player quirks) cannot direct-play untouched.
func DirectPlayDolbyVisionRejection(v *core.StreamInfo, caps core.ClientCaps, opts core.DecideOptions) string {
	if v == nil || !v.DolbyVision {
		return ""
	}
	if reason := hdr10BaseReason(v, caps, opts); reason != "" {
		return reason
	}
	return rangeOK(v, caps, opts.DirectPlay)
}

// hasHDR10Base reports a Dolby Vision HEVC stream whose compatible HDR10
// base layer an HDR10 client can show unchanged. Profile 5 has no HDR10 base
// and must not be stripped.
func hasHDR10Base(v *core.StreamInfo, caps core.ClientCaps) bool {
	if v == nil || v.Codec != "hevc" || !v.DolbyVision || !caps.HDR10 || core.DolbyVisionBaseRange(v) != rangeHDR10 {
		return false
	}
	// The profile 8.1 compatibility ID identifies the HDR10 base even if
	// the source probe did not report a transfer characteristic.
	if core.EffectiveDolbyVisionProfile(v) == 8 && v.DolbyVisionCompatibilityID == 1 {
		switch v.ColorTransfer {
		case "", "unknown", "unspecified", "smpte2084":
			return v.DolbyVisionELPresent == nil || !*v.DolbyVisionELPresent
		}
	}
	if v.ColorTransfer != "smpte2084" {
		return false
	}
	switch v.DolbyVisionProfile {
	case 7:
		return v.DolbyVisionCompatibilityID == 6
	case 8:
		if v.DolbyVisionCompatibilityID == 1 {
			return true
		}
		// Some Blu-ray remuxes retain the profile 7 compatibility ID after
		// conversion to single-layer profile 8. Require independent HDR10
		// signal evidence before stripping the Dolby Vision metadata.
		return v.DolbyVisionCompatibilityID == 6 && v.DolbyVisionBLPresent != nil &&
			v.DolbyVisionELPresent != nil && !*v.DolbyVisionELPresent &&
			v.BitDepth == 10 && v.ColorPrimaries == "bt2020" && v.ColorSpace == "bt2020nc"
	}
	return false
}

// HasDV81HDR10Base reports whether a Dolby Vision 8.1 source can be
// stripped for an HDR10 output, including probes without transfer metadata.
func HasDV81HDR10Base(v *core.StreamInfo, caps core.ClientCaps) bool {
	return hasHDR10Base(v, caps) && core.EffectiveDolbyVisionProfile(v) == 8 && v.DolbyVisionCompatibilityID == 1
}

// HasHDR10Base is hasHDR10Base for callers outside the package.
func HasHDR10Base(v *core.StreamInfo, caps core.ClientCaps) bool { return hasHDR10Base(v, caps) }

// SegmentedVideoCopyOK reports whether codec may be copied into this
// client's segmented output when the client declared a streaming target.
func SegmentedVideoCopyOK(caps core.ClientCaps, codec string) bool {
	if caps.EffectiveAlwaysEncodeVideo() {
		return false
	}
	return len(caps.TranscodeVideoCodecs) == 0 || slices.Contains(caps.TranscodeVideoCodecs, codec)
}

func rokuRejectsHLSVideo(caps core.ClientCaps, codec string) bool {
	return (codec == "av1" || codec == "av01") &&
		(strings.EqualFold(caps.Platform, "Roku") || strings.Contains(strings.ToLower(caps.Product), "roku"))
}

// HLSVideoCopyOK also checks codecs that a client supports only in files or DASH.
func HLSVideoCopyOK(caps core.ClientCaps, codec string) bool {
	return SegmentedVideoCopyOK(caps, codec) && !rokuRejectsHLSVideo(caps, codec)
}

// HLSOutputCodecs resolves the codecs emitted by the base HLS mux. Copied
// tracks use their source codecs, and an absent track has an empty codec.
func HLSOutputCodecs(q core.HLSRequest) (video, audio string) {
	d := q.Decision
	if v := q.Info.Video(); v != nil {
		video = d.VideoCodec
		if d.VideoCopy {
			video = v.Codec
		} else if video == "" {
			video = "h264"
		}
	}
	a := findStream(q.Info, d.AudioStream, "audio")
	if d.AudioStream < 0 {
		a = pickAudio(q.Info, -1)
	}
	if a != nil {
		audio = d.AudioCodec
		if d.AudioCopy {
			audio = a.Codec
		} else if audio == "" {
			audio = "aac"
		}
	}
	if len(q.Info.Streams) == 0 {
		return d.VideoCodec, d.AudioCodec
	}
	return video, audio
}

// SegmentedAudioCopyOK reports whether codec may be copied into this
// client's segmented output: its streaming target lists it, when it declares
// one, the muxer supports it, and neither the client registry nor a
// remembered stall refuses it.
func SegmentedAudioCopyOK(caps core.ClientCaps, codec string) bool {
	if len(caps.TranscodeAudioCodecs) > 0 && !slices.Contains(caps.TranscodeAudioCodecs, codec) {
		return false
	}
	return !segmentedAudioRefused(caps, codec)
}

func segmentedAudioRefused(caps core.ClientCaps, codec string) bool {
	if codec == "truehd" || codec == "mlp" {
		return true
	}
	if caps.SegmentedDTSOff && !caps.OwnerPlayback.SupportsAudio(codec) {
		switch codec {
		case "dts", "dca", "dtshd", "dts-hd", "dca-ma", "dtshd_ma":
			return true
		}
	}
	if HLSContainer(caps, "", codec) == ContainerMatroska && !matroskaAudioOK(codec, true) {
		return true
	}
	if caps.SegmentedSurroundOff && core.IsSurroundAudioCodec(codec) && !caps.OwnerPlayback.SupportsAudio(codec) {
		return true
	}
	return clientreg.SegmentedAudioRefused(clientreg.Identity{Product: caps.Product, Platform: caps.Platform, Device: caps.Device, Version: caps.Version}, codec)
}

// androidClient reports an Android player (Plex sends Platform "Android";
// some callers only know the product name).
func androidClient(caps core.ClientCaps) bool {
	identity := strings.ToLower(caps.Platform + " " + caps.Product + " " + caps.Device)
	return strings.Contains(identity, "android") || strings.Contains(identity, "shield") || strings.Contains(identity, "google tv")
}

// Vela's Android TV player handles profile 7 before it reaches the decoder.
// Exact variants come from the player only if the registry and owner leave
// the profile list unset.
func velaAndroidTVDeclaresDV7(caps core.ClientCaps) bool {
	switch strings.ToLower(strings.TrimSpace(caps.Platform)) {
	case "androidtv", "android-tv", "android tv":
		return caps.Protocol == "vela" && !caps.DolbyVisionBaseOnly && slices.Contains(caps.DVProfileVariants, "7")
	}
	return false
}

// A profile number alone does not describe an Android decoder's input. In
// particular profile 8.4 is HLG, unlike the HDR10-compatible 8.1 supported by
// Shield. Unknown variants must be converted rather than copied with DV tags.
func supportsDVStream(caps core.ClientCaps, v *core.StreamInfo, original bool) bool {
	if !SupportsDVProfile(caps, v.DolbyVisionProfile) {
		return false
	}
	if len(caps.DVProfileVariants) > 0 {
		var variant string
		switch v.DolbyVisionProfile {
		case 5:
			variant = "5"
		case 7:
			variant = "7"
		case 8:
			variant = fmt.Sprintf("8.%d", v.DolbyVisionCompatibilityID)
		}
		if !slices.Contains(caps.DVProfileVariants, variant) {
			return false
		}
	}
	if !androidClient(caps) {
		return true
	}
	switch v.DolbyVisionProfile {
	case 5:
		return v.DolbyVisionELPresent == nil || !*v.DolbyVisionELPresent
	case 7:
		return (caps.DVProfilesForced || (original && velaAndroidTVDeclaresDV7(caps))) &&
			v.DolbyVisionCompatibilityID == 6 &&
			(v.DolbyVisionBLPresent == nil || *v.DolbyVisionBLPresent)
	case 8:
		return v.DolbyVisionCompatibilityID == 1 &&
			(v.DolbyVisionBLPresent == nil || *v.DolbyVisionBLPresent) &&
			(v.DolbyVisionELPresent == nil || !*v.DolbyVisionELPresent)
	}
	return false
}
