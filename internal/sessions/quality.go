package sessions

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func (b *Broker) ProactiveFallbackAvailable() bool {
	if b.videoTranscodingOff() {
		return false
	}
	provider, ok := b.deps.Transcoder.(interface{ ProactiveFallbackAvailable() bool })
	return ok && provider.ProactiveFallbackAvailable()
}

// ProactiveFallbackAvailableFor reports whether proactive quality fallback
// (transcoded lower-bitrate rungs) is available for viewer v.
func (b *Broker) ProactiveFallbackAvailableFor(v *core.Viewer) bool {
	if !b.ProactiveFallbackAvailable() {
		return false
	}
	if v != nil {
		var caps core.ClientCaps
		b.stampViewerTranscoding(v, &caps)
		if caps.NoVideoTranscode {
			return false
		}
	}
	return true
}

func (b *Broker) qualityPlan(ctx context.Context, s *brokerSession, viewer *core.Viewer) ([]core.QualityVariant, []core.QualityLimitation, error) {
	if s.public.Protocol != "vela" || s.live || s.restored {
		return nil, nil, nil
	}
	caps := s.caps
	b.stampViewerTranscoding(viewer, &caps)
	if b.videoOff(caps) {
		return nil, nil, nil
	}
	if !b.ProactiveFallbackAvailableFor(viewer) {
		return nil, nil, nil
	}
	if !b.currentMediaPolicy(ctx, viewer, s) {
		return nil, nil, nil
	}
	if s.allowTranscoding != nil && !*s.allowTranscoding {
		return nil, nil, nil
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil {
		return nil, nil, core.ErrNotAvailable
	}
	if s.sourcePinned && sourceRevision(ps) != s.sourceETag {
		return nil, nil, frontend.ErrSourceGone
	}
	dec := s.decision
	options := s.opts
	// A DirectPlay decision carries no transcode output codecs, so the HLS
	// ladder must be re-decided with DirectPlay disabled. This covers both the
	// original_runtime re-pin and a plain direct-play decision (reason ""),
	// where the empty codecs would otherwise fail profileDeliveryAllowed and
	// drop the HLS rungs.
	if dec.Kind == core.DecisionDirectPlay {
		options.DirectPlay = false
		var err error
		dec, err = b.decideProfile(ps, frontend.PlanRequest{Viewer: viewer, Device: s.public.Device, Protocol: s.public.Protocol, Item: s.public.Item, Caps: s.caps, Intent: frontend.PlayIntent{Options: options, AllowTranscoding: s.allowTranscoding}})
		if err != nil {
			return nil, nil, nil
		}
	}
	dec, allowed := b.hlsOutputDecision(ps, s.caps, options, s.allowTranscoding, dec)
	if !allowed || dec.Container == "mkv" {
		return nil, nil, nil
	}
	variants, limits := b.qualityVariants(ps.Info, dec, s, s.caps, b.qualityBitrateCap(ctx, s, viewer, ps.Info.BitrateKbps), fixedQuality)
	if hs, ok := b.transcodeSession(s.public.ID); ok {
		if output, ok := hs.(interface{ Decision() core.Decision }); ok {
			actual := output.Decision()
			if actual.ReasonCode == transcode.ReasonEncoderBusy && actual.MaxHeight > 0 {
				dr := transcode.OutputDynamicRange(ps.Info, actual)
				_, height := transcode.DecisionOutputSize(ps.Info.Video(), actual)
				seen := map[int]bool{}
				for _, v := range variants {
					if v.Rung.Height > height && v.Rung.DynamicRange == dr && v.Rung.Codec == actual.VideoCodec && v.StepHeight > 0 && !seen[v.StepHeight] {
						limits = append(limits, core.QualityLimitation{Height: v.StepHeight, Reason: transcode.ReasonEncoderBusy})
						seen[v.StepHeight] = true
					}
				}
			}
		}
	}
	return variants, limits, nil
}

func (b *Broker) qualityBitrateCap(ctx context.Context, s *brokerSession, viewer *core.Viewer, demand int) int {
	kbps := s.opts.MaxBitrateKbps
	if s.caps.MaxBitrateKbps > 0 && (kbps == 0 || s.caps.MaxBitrateKbps < kbps) {
		kbps = s.caps.MaxBitrateKbps
	}
	if b.deps.BitrateLimit != nil {
		if limit := b.deps.BitrateLimit(viewer); limit > 0 && (kbps == 0 || limit < kbps) {
			kbps = limit
		}
	}
	if s.caps.Remote && b.deps.RemoteBitrateLimit != nil {
		if limit := b.deps.RemoteBitrateLimit(); limit > 0 && (kbps == 0 || limit < kbps) {
			kbps = limit
		}
	}
	if b.deps.ApplyRuleLimits != nil {
		probe := s.caps
		probe.MaxBitrateKbps = 0
		if limit := b.deps.ApplyRuleLimits(ctx, probe, viewer, nil).MaxBitrateKbps; limit > 0 && (kbps == 0 || limit < kbps) {
			kbps = limit
		}
	}
	if s.caps.Remote && b.deps.RemoteUploadCap != nil {
		if limit, fromBudget := b.deps.RemoteUploadCap(ctx, s.playID, s.caps, true, kbps, demand); fromBudget && limit > 0 && (kbps == 0 || limit < kbps) {
			kbps = limit
		}
	}
	return kbps
}

func (b *Broker) addVelaQualityRungs(ctx context.Context, request *core.HLSRequest, s *brokerSession, viewer *core.Viewer) error {
	// A track change can rebuild the HLS output before it replaces
	// the session's previous audio mapping and subtitle burn-in decision.
	output := *s
	output.decision = request.Decision
	variants, _, err := b.qualityPlan(ctx, &output, viewer)
	if err != nil {
		return err
	}
	request.QualityRungs = true
	for _, variant := range variants {
		request.QualityVariants = append(request.QualityVariants, variant)
		request.QualityRungIDs = append(request.QualityRungIDs, variant.Rung.ID)
	}
	return nil
}

func uhdVideoCopy(info core.MediaInfo, d core.Decision) bool {
	v := info.Video()
	return d.VideoCopy && v != nil && (v.Width >= 3800 || v.Height >= 2000)
}

// Media3's cold bandwidth estimate can select an SD encode even when the
// copy leads the master. Keep the source video for uncapped local Android
// TV playback (Android, Google and Fire TV all use Media3), with separate
// fixed paths for step-down and manual quality.
func prefersVelaLocalCopy(s *brokerSession, d core.Decision, maxKbps int) bool {
	if s.public.Protocol != "vela" || s.live || s.caps.Remote || maxKbps > 0 || !d.VideoCopy {
		return false
	}
	for _, platform := range []string{s.caps.Platform, s.public.Device.Platform} {
		switch strings.ToLower(strings.TrimSpace(platform)) {
		case "androidtv", "android-tv", "android tv", "googletv", "google-tv", "google tv", "firetv", "fire-tv", "fire tv":
			return true
		}
	}
	return false
}

// adaptiveSet decides an adaptive HLS presentation over an HLS decision
// without starting it: the shared base and its variants, or why it would
// carry a single variant.
func (b *Broker) adaptiveSet(ps *core.PlaySession, s *brokerSession, dec core.Decision, maxKbps int) (core.Decision, []core.QualityVariant, []core.QualityLimitation, string) {
	if s.allowTranscoding != nil && !*s.allowTranscoding || b.videoOff(s.caps) {
		return dec, nil, nil, "transcoding_disabled"
	}
	copyPeak := 0
	if dec.VideoCopy {
		copyPeak = transcode.HLSCopyPeakKbps(ps.Info, 0)
	}
	if uhdVideoCopy(ps.Info, dec) && (maxKbps == 0 || copyPeak > 0 && copyPeak <= maxKbps) {
		base, variants, limits, reason := b.adaptiveVariants(ps, s, dec, maxKbps)
		codecs := s.caps.DeliveryVideoCodecs()
		if reason == "" && slices.ContainsFunc(variants, func(v core.QualityVariant) bool {
			return slices.Contains(codecs, v.Decision.VideoCodec) && (copyPeak == 0 || v.Rung.Bandwidth < copyPeak*1000)
		}) {
			return base, variants, limits, ""
		}
	}
	if prefersVelaLocalCopy(s, dec, maxKbps) {
		return dec, nil, nil, "local_video_copy"
	}
	// Decoder support for both codecs does not promise switching across
	// them. Keep the fallback ladder in the re-negotiated decoder family.
	base := b.adaptiveVideoDecision(ps, s, dec)
	if maxKbps > 0 && copyPeak > maxKbps && transcode.OutputDynamicRange(ps.Info, dec) == "dv" {
		if encoded, ok := b.budgetedHLSEncode(ps, s, dec, maxKbps); ok {
			base = encoded
		}
	}
	planned, variants, limits, reason := b.adaptiveVariants(ps, s, base, maxKbps)
	if reason != "" {
		return dec, nil, nil, reason
	}
	return planned, variants, limits, ""
}

func (b *Broker) adaptiveVariants(ps *core.PlaySession, s *brokerSession, base core.Decision, maxKbps int) (core.Decision, []core.QualityVariant, []core.QualityLimitation, string) {
	var shared bool
	if s.public.Protocol == "vela" {
		base, shared = transcode.VelaAdaptiveSelectedAudio(ps.Info, base, s.caps, maxKbps)
	} else {
		base, shared = transcode.AdaptiveAudio(ps.Info, base, s.caps)
	}
	if !shared || !profileDeliveryAllowed(s.caps.Profiles, base, ps.Info, "hls") {
		return base, nil, nil, "shared_audio_unavailable"
	}
	variants, limits := b.qualityVariants(ps.Info, base, s, s.caps, maxKbps, adaptiveQuality)
	return base, variants, limits, ""
}

func noAdaptiveRungs(limits []core.QualityLimitation) string {
	for _, limit := range limits {
		if limit.Reason == "encoder_hevc_unavailable" || limit.Reason == "dynamic_range_unavailable" {
			return limit.Reason
		}
	}
	return "no_compatible_rungs"
}

// AdaptiveHLSUnavailable reports, from decisions alone, why an adaptive HLS
// start of this Vela session at its current options would carry a single
// variant: the reason StartStream passes to the encoder, or "" for a switching
// set. The answer is advisory: gates the encoder applies to the started run are
// not covered. It reads no media bytes, probes nothing, waits for no encoder
// and starts no stream; it takes brief locks, looks up the viewer's policy and
// may stat a pinned local source. An error means HLS would not start.
func (b *Broker) AdaptiveHLSUnavailable(ctx context.Context, a frontend.SessionAccess, id string) (string, error) {
	s, viewer, err := b.accessSessionBinding(ctx, a, id, true, false)
	if err != nil {
		return "", err
	}
	if viewer.ID != s.public.ViewerID {
		if viewer, err = b.deps.ActiveViewer(ctx, s.public.ViewerID); err != nil {
			return "", err
		}
	}
	if s.public.Protocol != "vela" || s.live || s.restored || s.originalFailure || b.deps.Transcoder == nil || !b.currentMediaPolicy(ctx, viewer, s) {
		return "", core.ErrNotAvailable
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || ps.Info.Video() == nil || s.sourcePinned && sourceRevision(ps) != s.sourceETag {
		return "", core.ErrNotAvailable
	}
	// As StartStream re-decides an original or direct-play session for HLS.
	dec, options := s.decision, s.opts
	if dec.Reason == "original_runtime" || dec.Kind == core.DecisionDirectPlay {
		options.DirectPlay = false
		if dec, err = b.decideProfile(ps, frontend.PlanRequest{Viewer: viewer, Device: s.public.Device, Protocol: s.public.Protocol, Item: s.public.Item, Caps: s.caps, Intent: frontend.PlayIntent{Options: options, AllowTranscoding: s.allowTranscoding}}); err != nil {
			return "", err
		}
	}
	if len(textSubtitleStreams(string(s.public.Protocol), s.caps, ps.Info)) > 0 && dec.Kind == core.DecisionDirectPlay {
		segmented := options
		segmented.DirectPlay, segmented.SubtitleStream, segmented.BurnSubtitles = false, -1, false
		dec = b.deps.Transcoder.Decide(ps.Info, s.caps, segmented)
	}
	dec, allowed := b.hlsOutputDecision(ps, s.caps, options, s.allowTranscoding, dec)
	if !allowed || b.videoOff(s.caps) && decisionEncodesVideo(dec, ps.Info) ||
		s.allowTranscoding != nil && !*s.allowTranscoding && decisionEncodes(dec, ps.Info) ||
		!profileDeliveryAllowed(s.caps.Profiles, dec, ps.Info, "hls") || dec.Kind == core.DecisionRemux && !options.DirectStream {
		return "", core.ErrNotAvailable
	}
	demand := 0
	if s.caps.Remote && dec.VideoCopy {
		demand = transcode.HLSCopyPeakKbps(ps.Info, 0)
	}
	maxKbps := b.qualityBitrateCap(ctx, s, viewer, demand)
	_, variants, limits, unavailable := b.adaptiveSet(ps, s, dec, maxKbps)
	if unavailable == "" && len(variants) == 0 {
		unavailable = noAdaptiveRungs(limits)
	}
	if maxKbps > 0 && dec.VideoCopy && len(variants) == 0 && unavailable != "local_video_copy" {
		if peak := transcode.HLSCopyPeakKbps(ps.Info, 0); peak == 0 || peak > maxKbps {
			return "", core.ErrNotAvailable
		}
	}
	return unavailable, nil
}

// Use a single H.264 decoder across an SDR adaptive presentation when the
// client accepts it. Preserve the negotiated codec for HDR sources, including
// those already planned as a tone-mapped encode.
func (b *Broker) adaptiveVideoDecision(ps *core.PlaySession, s *brokerSession, d core.Decision) core.Decision {
	v := ps.Info.Video()
	if s.public.Protocol != "vela" || d.ClientOpeningCapKbps > 0 || v == nil || d.VideoCodec != "hevc" || !s.caps.SupportsVideo("h264") ||
		v.DolbyVision || v.ColorTransfer == "smpte2084" || v.ColorTransfer == "arib-std-b67" {
		return d
	}
	caps := s.caps
	caps.TranscodeVideoCodecs = []string{"h264"}
	opts := s.opts
	opts.DirectPlay, opts.DirectStream, opts.Protocol = false, false, core.ProtocolHLS
	opts.AudioStream = d.AudioStream
	opts.SubtitleStream, opts.BurnSubtitles = d.SubtitleStream, d.BurnSubtitles
	encoded := b.deps.Transcoder.Decide(ps.Info, caps, opts)
	encoded, ok := constrainedH264(encoded, ps.Info, caps, b.h264EncoderVerified())
	if ok && encoded.VideoCodec == "h264" && profileDeliveryAllowed(caps.Profiles, encoded, ps.Info, "hls") {
		return encoded
	}
	return d
}

type qualityMode uint8

const (
	fixedQuality qualityMode = iota
	adaptiveQuality
	adaptiveSDRQuality
)

func (b *Broker) qualityVariants(info core.MediaInfo, dec core.Decision, s *brokerSession, caps core.ClientCaps, kbps int, mode qualityMode) ([]core.QualityVariant, []core.QualityLimitation) {
	adaptive := mode == adaptiveQuality
	// This ladder is for encoded alternatives. The original copy is offered separately.
	width := stricterLimit(s.opts.MaxWidth, s.opts.EncodeMaxWidth)
	height := stricterLimit(stricterLimit(s.opts.MaxHeight, caps.MaxHeight), s.opts.EncodeMaxHeight)
	height = stricterLimit(height, transcode.SDROutputHeightLimit(info.Video(), s.opts, adaptive && dec.ToneMap))
	if adaptive && dec.ToneMap {
		// A speed-based starting size belongs to the base encode. The
		// other variants still have to fit the requested and decoder limits.
		switch dec.ReasonCode {
		case transcode.ReasonEncoderToneMapCapacity, transcode.ReasonEncoderToneMapCalibrationPending:
			if s.opts.QualityPinned {
				height = stricterLimit(height, dec.MaxHeight)
			}
		default:
			height = stricterLimit(height, dec.MaxHeight)
		}
	}
	support := transcode.QualitySupport{}
	if provider, ok := b.deps.Transcoder.(interface {
		AdaptiveQualitySupport(core.MediaInfo, core.Decision) transcode.QualitySupport
	}); adaptive && ok {
		support = provider.AdaptiveQualitySupport(info, dec)
	} else if provider, ok := b.deps.Transcoder.(interface {
		QualitySupport() transcode.QualitySupport
	}); ok {
		support = provider.QualitySupport()
	}
	plan := transcode.VelaQualityVariants
	switch mode {
	case adaptiveQuality:
		caps.Protocol = core.Protocol(s.public.Protocol)
		plan = transcode.AdaptiveQualityVariants
	case adaptiveSDRQuality:
		plan = transcode.VelaAdaptiveSDRVariants
	}
	variants, limits := plan(info, dec, caps, width, height, kbps, support)
	out := variants[:0]
	for _, variant := range variants {
		if variant.Rung.Height <= 0 {
			continue
		}
		limitHeight := variant.StepHeight
		if limitHeight <= 0 {
			limitHeight = variant.Rung.Height
		}
		if limit := transcode.SDROutputHeightLimit(info.Video(), s.opts, variant.Decision.ToneMap); limit > 0 && variant.Rung.Height > limit {
			limits = append(limits, core.QualityLimitation{Height: limitHeight, Reason: "resolution_limit"})
			continue
		}
		d, ok := constrainedH264(variant.Decision, info, caps, caps.StartupAVC || b.h264EncoderVerified())
		if !ok || !profileDeliveryAllowed(caps.Profiles, d, info, "hls") {
			limits = append(limits, core.QualityLimitation{Height: limitHeight, Reason: "decoder_profile_limit"})
			continue
		}
		if decisionEncodesVideo(d, info) {
			if err := b.admitPlannedEncoder(info, d, s.public.ID); err != nil {
				reason := "encoder_unavailable"
				if d.ToneMap {
					reason = "encoder_tonemap_unavailable"
				}
				if errors.Is(err, transcode.ErrVAAPIToneCapacity) {
					reason = transcode.ReasonEncoderBusy
				}
				var graph *transcode.GraphError
				if errors.As(err, &graph) && graph.Code != "" {
					reason = graph.Code
				}
				// A tone-map speed estimate or temporary load can change
				// by the time the player requests the variant.
				if !adaptive || (reason != transcode.ReasonEncoderToneMapCapacity && reason != transcode.ReasonEncoderBusy) {
					limits = append(limits, core.QualityLimitation{Height: limitHeight, Reason: reason})
					continue
				}
			}
		}
		variant.Decision = d
		out = append(out, variant)
	}
	filteredLimits := limits[:0]
	for _, l := range limits {
		if l.Height > 0 {
			filteredLimits = append(filteredLimits, l)
		}
	}
	if len(filteredLimits) == 0 {
		filteredLimits = nil
	}
	return out, filteredLimits
}

func (b *Broker) qualityRungs(ctx context.Context, s *brokerSession, viewer *core.Viewer) ([]core.HLSRung, error) {
	variants, _, err := b.qualityPlan(ctx, s, viewer)
	out := make([]core.HLSRung, 0, len(variants))
	for _, variant := range variants {
		out = append(out, variant.Rung)
	}
	return out, err
}

// QualityLimitations reports stable reason codes without starting media work.
func (b *Broker) QualityLimitations(ctx context.Context, a frontend.SessionAccess, id string) ([]core.QualityLimitation, error) {
	s, v, err := b.access(ctx, a, id)
	if err != nil {
		return nil, err
	}
	_, limits, err := b.qualityPlan(ctx, s, v)
	return limits, err
}

func (b *Broker) QualityRungs(ctx context.Context, a frontend.SessionAccess, id string) ([]core.HLSRung, error) {
	s, v, err := b.access(ctx, a, id)
	if err != nil {
		return nil, err
	}
	return b.qualityRungs(ctx, s, v)
}

func (b *Broker) PrepareQuality(ctx context.Context, a frontend.SessionAccess, id, rung string, position time.Duration) (string, time.Duration, error) {
	rungs, err := b.QualityRungs(ctx, a, id)
	if err != nil {
		return "", 0, err
	}
	allowed := false
	for _, r := range rungs {
		if r.ID == rung {
			allowed = true
		}
	}
	if !allowed {
		return "", 0, core.ErrNotAvailable
	}
	s, _, err := b.access(ctx, a, id)
	if err != nil {
		return "", 0, err
	}
	origin := position
	if hs, ok := b.transcodeSession(id); ok && hs != nil {
		origin = s.streamPosition
	}
	url, err := b.StartStream(ctx, a, id, frontend.StreamRequest{
		Format: frontend.StreamHLS, Position: origin, SegmentDuration: s.segmentDuration,
		LazyStart: true, Continuous: true, PrepareOnly: true,
	})
	if err != nil {
		return "", 0, err
	}
	hs, ok := b.transcodeSession(id)
	if !ok {
		return "", 0, core.ErrNotAvailable
	}
	preparer, ok := hs.(interface {
		PrepareRung(context.Context, string, time.Duration) error
	})
	if !ok {
		return "", 0, core.ErrNotAvailable
	}
	if err = preparer.PrepareRung(ctx, rung, position); err != nil {
		return "", 0, err
	}
	if clock, ok := hs.(interface{ TimelineOrigin() time.Duration }); ok {
		origin = clock.TimelineOrigin()
	}
	return url, origin, nil
}

// sdrFallbackMaxHeight and sdrFallbackMaxVideoKbps bound the SDR alternative
// an HDR master offers: a 1080p tone-mapped encode any AVPlayer decodes.
const (
	sdrFallbackMaxHeight    = 1080
	sdrFallbackMaxVideoKbps = 8000
)

// sdrFallbackVariant is the tone-mapped SDR rung listed after the HDR
// variants of an AVPlayer client's master. Vela declares HDR from
// AVPlayer.availableHDRModes; an Apple TV whose output runs in SDR still
// declares HDR10, then fetches a PQ-only master and its media playlist and
// never loads the init. AVPlayer needs an SDR variant to select there. The
// rung is lazy like every quality rung: it encodes only if fetched.
func (b *Broker) sdrFallbackVariant(info core.MediaInfo, dec core.Decision, s *brokerSession, kbps int, adaptive bool) (core.QualityVariant, bool) {
	if s.public.Protocol != "vela" || s.live || !avPlayerPlatform(s.caps.Platform, s.public.Device.Platform) || !transcode.HDROutput(info, dec) {
		return core.QualityVariant{}, false
	}
	caps := s.caps
	caps.HDRFormats, caps.HDR10, caps.DolbyVision, caps.ExplicitNoHDR = nil, false, false, true
	mode := fixedQuality
	if adaptive {
		mode = adaptiveSDRQuality
	}
	variants, _ := b.qualityVariants(info, dec, s, caps, kbps, mode)
	best, found := core.QualityVariant{}, false
	for _, q := range variants {
		if q.Rung.DynamicRange != "sdr" || !q.Decision.ToneMap || q.Rung.Height > sdrFallbackMaxHeight || q.Rung.VideoBitrate > sdrFallbackMaxVideoKbps*1000 {
			continue
		}
		if !found || q.Rung.Height > best.Rung.Height || (q.Rung.Height == best.Rung.Height && q.Rung.VideoBitrate > best.Rung.VideoBitrate) {
			best, found = q, true
		}
	}
	return best, found
}

func avPlayerPlatform(platforms ...string) bool {
	for _, p := range platforms {
		switch strings.ToLower(strings.TrimSpace(p)) {
		case "tvos", "ios", "ipados", "macos", "visionos", "appletv":
			return true
		}
	}
	return false
}

// addSDRFallback lists the SDR alternative of an HDR Vela master for an
// AVPlayer client, when transcoding is allowed and one fits the policy caps.
func (b *Broker) addSDRFallback(request *core.HLSRequest, info core.MediaInfo, dec core.Decision, s *brokerSession, kbps int) {
	if s.allowTranscoding != nil && !*s.allowTranscoding || b.videoOff(s.caps) {
		return
	}
	q, ok := b.sdrFallbackVariant(info, dec, s, kbps, request.AdaptiveHLS)
	if !ok {
		return
	}
	for _, id := range request.QualityRungIDs {
		if id == q.Rung.ID {
			request.SDRFallbackRungID = id
			return
		}
	}
	request.QualityRungs = true
	request.QualityVariants = append(request.QualityVariants, q)
	request.QualityRungIDs = append(request.QualityRungIDs, q.Rung.ID)
	request.SDRFallbackRungID = q.Rung.ID
}
