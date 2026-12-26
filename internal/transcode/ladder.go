package transcode

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The ABR ladder: one session, one shared segment Timeline, several
// rungs. The primary rung ("base", track 0) is the decision the session
// was started with; lower rungs are transcodes planned from the same
// decision. One steady encoder runs; a rendition switch briefly retains
// the old encoder until the requested replacement segment is ready. A request on an
// idle rung restarts the encoder at that segment with the rung's
// decision (unused rungs are therefore stopped, not just paused, which
// is the cheapest idle state). Segment files are kept per rung (the
// primary in the session dir, rungs in rung-<id>/ subdirs) because the
// same segment number has different bytes per rung.
//
// DASH uses the same rungs: representations 0 (primary video) and 1
// (audio) keep their historic numbering, extra video representations
// are numbered after them. The DASH muxer still produces one video +
// one audio stream per run; the run's video chunks are regrouped into
// whichever video representation the client asked for.

// rung is one ladder variant.
type rung struct {
	id                    string
	decision              core.Decision
	width                 int
	height                int
	avgKbps               int // average total bitrate
	peakKbps              int
	codecs                string // RFC 6381, video,audio
	hevcLevel             int    // HEVC level_idc set in the adaptive encoder output
	adaptiveAudio         bool
	outsideRealtimeLadder bool
}

// ladderSteps are the candidate rungs below the source (id, height,
// total kbps).
var ladderSteps = []struct {
	id     string
	height int
	kbps   int
}{
	{"1080p8m", 1080, 8000},
	{"720p4m", 720, 4000},
	{"480p1500k", 480, 1500},
	{"360p800k", 360, 800},
}

// rungCodecs builds the codecs string of an encode/copy decision.
func rungCodecs(info core.MediaInfo, d core.Decision, outHeight int) string {
	v := info.Video()
	if v == nil {
		return ""
	}
	codec := v.Codec
	profile, depth := v.Profile, v.BitDepth
	if !d.VideoCopy {
		codec = d.VideoCodec
		if codec == "" {
			codec = "h264"
		}
		profile, depth = "", 8
		if codec == "hevc" && keepsHDR(v) && !d.ToneMap {
			depth = 10
		}
	}
	c := estimateCodecs(codec, profile, outHeight, depth)
	if !d.VideoCopy && codec == "h264" && d.H264Level > 0 {
		c = fmt.Sprintf("avc1.6400%02x", d.H264Level)
	}
	if enhancementSelected(d) {
		// Match the native builder's explicit High 4.1/5.1 contract rather
		// than the ordinary encoder's resolution-only level estimate.
		c = "avc1.640029"
		if d.Enhancement.Width*d.Enhancement.Height > 1920*1088 || v.FrameRate > 30 {
			c = "avc1.640033"
		}
	}
	// Rung codecs feed HLS masters; DASH takes only the video part.
	if audio := hlsAudioCodecs(segmentedAudioCodecs(info, d)); audio != "" {
		c += "," + audio
	}
	return c
}

// decisionTotalKbps is a decision's total (video+audio) average bitrate:
// what the stream carries, not the source file (which may hold more audio
// tracks, or audio the decision re-encodes).
func decisionTotalKbps(info core.MediaInfo, d core.Decision) int {
	return deliveryRates(info, d).total
}

func decisionAudioKbps(info core.MediaInfo, d core.Decision) int {
	return deliveryRates(info, d).audio
}

// EncodedBitrates returns the target rates used for the streams being encoded.
func EncodedBitrates(info core.MediaInfo, d core.Decision) (video, audio int) {
	rates := deliveryRates(info, d)
	if d.EncodesVideo(info) {
		video = rates.video
	}
	if !d.AudioCopy {
		audio = rates.audio
	}
	return video, audio
}

// buildRungs plans a session's ladder from its primary decision. Rungs at
// or above the primary's output height or average bitrate are omitted, so
// a client bitrate cap (already applied to the primary decision by
// Decide) also caps the ladder.
func buildRungs(info core.MediaInfo, primary core.Decision, adapt adaptiveSettings) []rung {
	v := info.Video()
	pw, ph := 0, 0
	if v != nil {
		if primary.VideoCopy {
			pw, ph = v.Width, v.Height
		} else {
			pw, ph = decisionOutputSize(v, primary)
		}
	}
	avg := decisionTotalKbps(info, primary)
	base := rung{
		id: "base", decision: primary, width: pw, height: ph,
		avgKbps: avg,
		codecs:  rungCodecs(info, primary, ph),
	}
	base.peakKbps = peakKbps(avg)
	if primary.VideoCopy {
		base.peakKbps = max(base.peakKbps, copyStreamPeakKbps(info, avg))
	}
	rungs := []rung{base}
	// Soft encode rungs under a video-copy primary follow abrLadderUnderCopy
	// (default on for upgrade compatibility with abrLadder). Set it false to
	// advertise only the Direct Stream / remux primary.
	if !adapt.Ladder || v == nil || (primary.VideoCopy && !adapt.LadderUnderCopy) {
		return rungs
	}
	audio := decisionAudioKbps(info, primary) // rungs carry the primary's audio
	below := avg
	// A rung is a genuine step down or nothing. Its class (720p, 480p…)
	// must be visibly below the primary's picture: release heights vary
	// (798, 800, 1036, 1040…), and a "720p" re-encode of a 798-line
	// picture is the same quality at a worse bitrate. Players switch to a
	// rung only when throughput cannot carry the variant above it, so a
	// rung close to that variant's bitrate is just a needless re-encode a
	// healthy link drifts onto.
	for _, step := range ladderSteps {
		if ph > 0 && step.height*100 > ph*rungMaxHeightPercent {
			continue
		}
		w, h := fitRungBox(v, step.height)
		// Advertise what the rung really sends: its video never drops
		// below the encoder floor, so copied lossless or surround audio can
		// make a "lower" rung no cheaper than the one above it.
		total := max(step.kbps, minRungVideoKbps+audio)
		if below > 0 && total*100 > below*rungMaxBitratePercent {
			continue
		}
		d := primary
		// Enhancement belongs only to the base. These are ordinary encodes
		// of the source, including when the base upscales beyond the source.
		d.Enhancement = core.VideoEnhancement{}
		d.Kind = core.DecisionTranscode
		d.VideoCopy, d.ConvertDolbyVision = false, false
		d.MaxHeight = h
		d.BitrateKbps = total
		// Keep the base's HEVC output when both endpoints support it.
		// Other lower rungs use SDR H.264.
		d.VideoCodec = "h264"
		d.ToneMap = primary.ToneMap || encodedRange(v) != rangeSDR
		if keepsHDR(v) && !primary.ToneMap && (primary.VideoCodec == "hevc" || (primary.VideoCopy && v.Codec == "hevc")) {
			d.VideoCodec = "hevc"
			d.ToneMap = false
		}
		d.Reason = primary.Reason + "; ABR rung " + step.id
		if enhancementSelected(primary) {
			d.Reason = "ordinary ABR rung " + step.id + " beneath RTX Video base"
		}
		rungs = append(rungs, rung{
			id: step.id, decision: d, width: w, height: h,
			avgKbps: total, peakKbps: peakKbps(total),
			codecs: rungCodecs(info, d, h),
		})
		if adapt.LadderSDRHEVC && encodedRange(v) == rangeSDR {
			// Preserve the original H.264 rendition for clients with an
			// earlier playlist. Both encoders still start only on request.
			hevc := rungs[len(rungs)-1]
			hevc.id += "-hevc"
			hevc.decision.VideoCodec = "hevc"
			hevc.codecs = rungCodecs(info, hevc.decision, h)
			rungs = append(rungs, hevc)
		}
		below = total
	}
	return rungs
}

func (m *Manager) useSDRHEVCLadder(req core.HLSRequest, proto string, d core.Decision) bool {
	return m.useSDRHEVCLadderFor(m.hardware(), req, proto, d)
}

func (m *Manager) useSDRHEVCLadderFor(st *hardwareState, req core.HLSRequest, proto string, d core.Decision) bool {
	// A copied HEVC base does not establish that this worker can encode
	// HEVC or that the client accepts HEVC in the transcode target.
	if st == nil || proto != core.ProtocolHLS || d.VideoCopy || d.ToneMap || d.VideoCodec != "hevc" ||
		!slices.Contains(req.LadderVideoCodecs, "hevc") {
		return false
	}
	for _, device := range st.devices() {
		if (runSpec{Info: req.Info, Decision: d, Accel: device.hw, Features: device.feat}).usesHW() {
			return true
		}
	}
	return false
}

// rungMaxHeightPercent bounds a rung's class height against the
// primary's picture height; a taller class is a near-duplicate of it.
const rungMaxHeightPercent = 85

// rungMaxBitratePercent bounds a rung's average bitrate against the
// variant above it, so a rung only ever answers a real throughput drop.
const rungMaxBitratePercent = 67

// copyStreamPeakKbps is a copied primary's peak segment rate as the
// stream carries it: the source file's peak less the bytes the stream
// does not send (audio tracks it drops or re-encodes smaller), which are
// near-constant. Advertising the file's peak would overstate BANDWIDTH and
// push a healthy link onto a lower rung.
func copyStreamPeakKbps(info core.MediaInfo, streamAvgKbps int) int {
	peak := HLSCopyPeakKbps(info, 0)
	if dropped := SourceBitrateKbps(info) - streamAvgKbps; dropped > 0 && streamAvgKbps > 0 {
		peak -= dropped
	}
	return peak
}

// fitRungBox fits v's display picture into the 16:9 box of a ladder class
// (1280x720 for 720p), never upscaling, so wide scope pictures shrink by
// width as release naming classes them. The size is what the encoder
// makes of the returned height (displayOutputSize), so the advertised
// RESOLUTION matches the rung's bytes.
func fitRungBox(v *core.StreamInfo, boxH int) (int, int) {
	w, h := displaySize(v)
	if w > 0 && h > 0 && w*9 > h*16 { // wider than 16:9: width bound
		boxH = even(h * boxH * 16 / (w * 9))
	}
	return outputSize(w, h, boxH)
}

func peakKbps(avg int) int {
	if avg <= 0 {
		return 0
	}
	p := avg * 12 / 10
	if p < avg+100 {
		p = avg + 100
	}
	return p
}

// rungTrack is the session track of a rung ID (-1 unknown). For DASH the
// track layout differs (see dashTrackForRung).
func (s *Session) rungTrack(id string) int {
	for i, r := range s.rungs {
		if r.id == id {
			if s.isDASH() {
				return dashTrackForRung(i)
			}
			return i
		}
	}
	return -1
}

// dashTrackForRung maps a rung index to its DASH session track: rung 0 is
// track 0 (video), track 1 is audio, further rungs follow.
func dashTrackForRung(rungIdx int) int {
	if rungIdx <= 0 {
		return 0
	}
	return rungIdx + 1
}

// rungForDashTrack is the inverse of dashTrackForRung for video tracks.
func rungForDashTrack(track int) int {
	if track <= 0 {
		return 0
	}
	return track - 1
}

func (s *Session) videoTrackForRung(rung int) int {
	if s.isDASH() {
		return dashTrackForRung(rung)
	}
	return rung
}

// audioTrackLocked is the DASH audio track index (-1 when there is none
// or the session is HLS).
func (s *Session) audioTrackLocked() int {
	if !s.isDASH() || s.dash == nil {
		return -1
	}
	for i, r := range s.dash.reps {
		if r.Kind == "audio" {
			return i
		}
	}
	return -1
}

// Rungs implements core.HLSLadderSession.
func (s *Session) Rungs() []core.HLSRung {
	s.mu.Lock()
	defer s.mu.Unlock()
	rungs := s.rungsLocked()
	if len(s.failedRungs) == 0 {
		return rungs
	}
	available := rungs[:0]
	for track, rung := range rungs {
		if !s.failedRungs[track] {
			available = append(available, rung)
		}
	}
	return available
}

func (s *Session) rungsLocked() []core.HLSRung {
	fr := 0.0
	if v := s.info.Video(); v != nil {
		fr = v.FrameRate
	}

	out := make([]core.HLSRung, 0, len(s.rungs))
	for t, r := range s.rungs {
		peak := s.rungPeakKbpsLocked(t)
		video, videoPeak, codec, dr := qualityMetadata(s.info, r)
		avg := r.avgKbps
		if s.boundedHLSVideo(r.decision) {
			// The steady segments carry the average and the VBR peak.
			rp := runPlan{decision: r.decision}
			s.boundHLSRateLocked(t, s.velaOpeningEndLocked(), &rp)
			if rate := rp.rate; rate.TargetKbps > 0 {
				avg = hlsMuxKbps(float64(rate.TargetKbps + decisionAudioKbps(s.info, r.decision)))
				video, videoPeak = rate.TargetKbps*1000, rate.MaxrateKbps*1000
			}
		}

		if s.velaRungSwitch && r.decision.VideoCopy && avg > 0 {
			avg = min(peak, hlsMuxKbps(float64(avg)))
		}

		frameRate := fr
		if s.adaptiveHLS && r.decision.H264FrameRate > 0 {
			frameRate = r.decision.H264FrameRate
		}
		codecs := r.codecs
		if s.velaRungSwitch && !r.decision.VideoCopy {
			frameRate = hlsOutputFPS(runSpec{Info: s.info, Decision: r.decision})
			if actual := s.outputCodecs[t]; actual != "" {
				videoCodec, audioCodec, _ := strings.Cut(actual, ",")
				codecs = videoCodec
				if audioCodec != "" {
					codecs += "," + hlsAudioCodecs(audioCodec)
				}
			}
		}
		supplemental := ""
		if v := s.info.Video(); v != nil && r.decision.VideoCopy && r.decision.ConvertDolbyVision {
			supplemental = dv8Supplemental(v.DolbyVisionLevel, "db1p")
		}
		out = append(out, core.HLSRung{
			SupplementalCodecs: supplemental,
			VideoCopy:          r.decision.VideoCopy, VideoBitrate: video, PeakVideoBitrate: videoPeak, Codec: codec, DynamicRange: dr,
			ID: r.id, Bandwidth: peak * 1000, AverageBandwidth: avg * 1000,
			Width: r.width, Height: r.height, Codecs: codecs, OutputCodecs: s.outputCodecs[t], OutputAudioChannels: s.outputAudioChannels[t], FrameRate: frameRate,
		})
	}
	return out
}

// AdaptiveRungs returns only variants that share a switchable clock and
// decoder family. The explicit quality menu may include other choices.
func (s *Session) AdaptiveRungs() []core.HLSRung {
	s.mu.Lock()
	defer s.mu.Unlock()
	rungs, _ := s.adaptiveRungsLocked()
	return rungs
}

// AdaptiveRungsWithin applies a client-specific ceiling before choosing one
// encode per size, so a cheaper encode at that size can still win.
func (s *Session) AdaptiveRungsWithin(bps int) []core.HLSRung {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.adaptiveRungsWithinBpsLocked(bps)
}

func (s *Session) adaptiveRungsWithinBpsLocked(bps int) []core.HLSRung {
	kbps := max(1, bps/1000)
	if s.adaptiveMaxKbps > 0 {
		kbps = min(kbps, s.adaptiveMaxKbps)
	}
	rungs, _ := s.adaptiveRungsWithinLocked(kbps)
	return rungs
}

// RungEncodeSpeed returns available speed evidence for a single rendition.
func (s *Session) RungEncodeSpeed(id string) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if track := s.rungTrack(id); !s.closed && !s.isDASH() && track >= 0 {
		_, speed := s.ladderRungSpeedLocked(track)
		return speed
	}
	return 0
}

// SDRFallbackRung implements core.HLSSDRFallbackSession: the tone-mapped
// rung an HDR (PQ/HLG) master also lists, after its HDR variants, so an
// AVPlayer on an SDR output has a variant it can select. Like every quality
// rung it encodes only once fetched. None when the base is already SDR.
func (s *Session) SDRFallbackRung() (core.HLSRung, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sdrFallback == "" || s.closed || s.isDASH() || len(s.rungs) < 2 {
		return core.HLSRung{}, false
	}
	rungs := s.rungsLocked()
	if rungs[0].DynamicRange == rangeSDR || rungs[0].DynamicRange == "" {
		return core.HLSRung{}, false
	}
	for t, r := range rungs[1:] {
		if r.ID == s.sdrFallback && r.DynamicRange == rangeSDR && r.Bandwidth > 0 &&
			s.adaptiveRungAdmittedLocked(t+1) && s.rungWithinAdaptiveCapLocked(t+1) {
			if s.adaptiveHLS && !adaptiveTracksMatch(s.rungs[t+1], s.rungs[0]) {
				continue
			}
			if s.velaRungSwitch {
				admission, speed := s.ladderRungSpeedLocked(t + 1)
				if admission < ladderAdmissionSpeed {
					continue
				}
				r.EncodeSpeed = speed
			}
			return r, true
		}
	}
	return core.HLSRung{}, false
}

// AdaptiveHLSUnavailable identifies the gate that prevented a switching set.
func (s *Session) AdaptiveHLSUnavailable() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, reason := s.adaptiveRungsLocked()
	return reason
}

func (s *Session) adaptiveRungsLocked() ([]core.HLSRung, string) {
	return s.adaptiveRungsWithinLocked(s.adaptiveMaxKbps)
}

func (s *Session) adaptiveRungsWithinLocked(capKbps int) ([]core.HLSRung, string) {
	if !s.adaptiveHLS {
		return nil, "adaptive_not_started"
	}
	out := make([]core.HLSRung, 0, len(s.rungs))
	if s.closed || len(s.rungs) == 0 {
		return out, "adaptive_not_started"
	}
	rungs := s.rungsLocked()
	rungs[0].Width, rungs[0].Height = s.adaptiveBaseSizeLocked()
	base := rungs[0]
	v := s.info.Video()
	reason := s.adaptiveUnavailable
	if reason == "" {
		switch {
		case s.container != ContainerFMP4 && s.container != ContainerMPEGTS:
			reason = "unsupported_container"
		case v == nil || v.VariableFrameRate || base.FrameRate <= 0 || s.plan == nil || s.plan.Total() <= 0 || s.rtxTimeline || s.copyFallback || s.sourceLimitKbps > 0:
			reason = "unsupported_timeline"
		case s.rungs[0].decision.VideoCopy && !s.adaptiveCopyAligned && !s.adaptiveExcludeCopy:
			reason = "copy_alignment_unverified"
		}
	}
	videoOff := s.videoTranscodingOff()
	capped := false
	var lowestEncode, unmeasured core.HLSRung
	for t, r := range rungs {
		d := s.rungs[t].decision
		if !s.adaptiveRungAdmittedLocked(t) {
			continue
		}
		if s.failedRungs[t] || r.Bandwidth <= 0 || (videoOff && d.EncodesVideo(s.info)) || (s.adaptiveExcludeCopy && d.VideoCopy) {
			continue
		}
		if t > 0 {
			// The base anchors the segment clock. An encoded base can be
			// cheaper than another admitted encode that shares that clock.
			copyCeiling := base.VideoCopy && r.Bandwidth >= base.Bandwidth
			duplicate := r.Bandwidth == base.Bandwidth && r.AverageBandwidth == base.AverageBandwidth &&
				r.Width == base.Width && r.Height == base.Height
			if copyCeiling || duplicate || r.Codec != base.Codec || r.DynamicRange != base.DynamicRange ||
				r.FrameRate != base.FrameRate || !adaptiveTracksMatch(s.rungs[t], s.rungs[0]) {
				continue
			}
		}
		if s.velaRungSwitch {
			admission, speed := s.ladderRungSpeedLocked(t)
			r.EncodeSpeed = speed
			if admission < ladderAdmissionSpeed && !(s.velaOpening != nil && admission == unknownLadderSpeed && (t == 0 || s.velaOpening.Uncertain && r.Bandwidth < base.Bandwidth)) {
				// With a cold calibration cache, keep one ordinary startup
				// rendition available. Unknown routes cannot form a switching
				// set, and a route with evidence of low speed cannot bootstrap.
				if admission == unknownLadderSpeed && (capKbps <= 0 || r.Bandwidth/1000 <= capKbps) && (unmeasured.Bandwidth == 0 ||
					r.Width*r.Height < unmeasured.Width*unmeasured.Height ||
					r.Width*r.Height == unmeasured.Width*unmeasured.Height && r.Bandwidth < unmeasured.Bandwidth) {
					unmeasured = r
				}
				continue
			}
		}
		if capKbps > 0 && r.Bandwidth/1000 > capKbps {
			capped = true
			if !d.VideoCopy && (lowestEncode.Bandwidth == 0 || r.Bandwidth < lowestEncode.Bandwidth) {
				lowestEncode = r
			}
			continue
		}
		out = append(out, r)
		if reason != "" {
			break
		}
	}
	// With a verified copy clock, keep one small cold encode available
	// to the player. The requested rung still goes through encoder admission.
	coldCopyFallback := len(out) == 1 && out[0].VideoCopy && reason == "" && s.adaptiveCopyAligned
	if (coldCopyFallback || len(out) == 0 && lowestEncode.Bandwidth == 0) && unmeasured.Bandwidth > 0 {
		out = append(out, unmeasured)
	}
	if len(out) == 0 && lowestEncode.Bandwidth > 0 {
		// Keep one playable encode when audio and video together exceed the
		// cap, preserving the published audio format and actual peak rate.
		out = append(out, lowestEncode)
	}
	if s.velaRungSwitch && s.velaOpening == nil {
		out = core.OneEncodePerResolution(out)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Bandwidth > out[j].Bandwidth })
	switch {
	case len(out) > 1:
		return out, ""
	case capped && (len(out) == 0 || reason == ""):
		return out, "bitrate_limit"
	case reason != "":
		return out, reason
	default:
		return out, "no_compatible_rungs"
	}
}

// AdaptivePlaybackRendition reports the latest rendition requested by the
// player. A session that has only published a master has no active rendition.
func (s *Session) AdaptivePlaybackRendition() core.HLSRung {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.adaptiveHLS || s.firstFFmpegAt.IsZero() {
		return core.HLSRung{}
	}
	track := s.lastStartedTrack
	if s.deliveredCount > 0 {
		track = s.deliveredTrack
	}
	if track < 0 || track >= len(s.rungs) {
		return core.HLSRung{}
	}
	rung := s.rungsLocked()[track]
	if track == 0 {
		rung.Width, rung.Height = s.adaptiveBaseSizeLocked()
	}
	return rung
}

// PreferAdaptiveOpening selects a manifest hint without starting an encoder.
func (s *Session) PreferAdaptiveOpening(previous core.HLSRung, budgetKbps int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	rungs, _ := s.adaptiveRungsLocked()
	if len(rungs) == 0 {
		s.preferredOpeningRendition = ""
		return ""
	}
	opening := AdaptiveOpeningRungs(rungs)[0]
	// Keep the current rendition when it still fits. A previously selected
	// WAN floor can yield to a better opening when the link has headroom.
	if retained := retainedAdaptiveRung(rungs, previous, opening, budgetKbps); retained.ID != "" {
		opening = retained
	} else if rungs[0].VideoCopy && (budgetKbps == 0 || (rungs[0].Bandwidth+999)/1000 <= budgetKbps) {
		opening = rungs[0]
	} else if autoQualityChanged(s.decision.Reason) {
		// The admitted base is already sized to what the server can encode.
		// Higher alternatives may become viable after capacity frees up.
		for _, r := range rungs {
			if r.ID == "base" && (budgetKbps == 0 || (r.Bandwidth+999)/1000 <= budgetKbps) {
				opening = r
				break
			}
		}
	} else if budgetKbps > 0 {
		for _, r := range rungs {
			if (r.Bandwidth+999)/1000 <= budgetKbps {
				opening = r
				break
			}
		}
	} else {
		for _, r := range rungs {
			better := r.Height > opening.Height || (r.Height == opening.Height && r.Bandwidth > opening.Bandwidth)
			if better && s.canPrimeMeasuredHDRLocked(r) {
				opening = r
			}
		}
	}
	// Restarting Auto can step down from the active rendition, but a
	// delivery estimate cannot skip viable intermediate renditions.
	if s.velaRungSwitch && budgetKbps > 0 && !autoQualityChanged(s.decision.Reason) && previous.Bandwidth > opening.Bandwidth {
		for _, candidate := range rungs {
			// The rebuilt ladder has already admitted the codec and range.
			if candidate.Bandwidth < previous.Bandwidth && candidate.Bandwidth > opening.Bandwidth &&
				(previous.Width <= 0 || candidate.Width <= previous.Width) &&
				(previous.Height <= 0 || candidate.Height <= previous.Height) {
				opening = candidate
				break
			}
		}
	}
	s.preferredOpeningRendition = opening.ID
	if s.runSeq == 0 && s.primedOpeningRendition == "" {
		// The demand-driven opening remains eligible for the existing
		// warm-after-floor path without changing the requested track.
		s.primedOpeningRendition = opening.ID
	}
	return opening.ID
}

func retainedAdaptiveRung(rungs []core.HLSRung, previous, opening core.HLSRung, budgetKbps int) core.HLSRung {
	if previous.ID == "" || IsVelaAdaptiveFloor(previous) && budgetKbps >= (opening.Bandwidth+999)/1000 {
		return core.HLSRung{}
	}
	var nearest core.HLSRung
	for _, r := range rungs {
		if budgetKbps > 0 && (r.Bandwidth+999)/1000 > budgetKbps || r.Codec != previous.Codec || r.DynamicRange != previous.DynamicRange || r.VideoCopy != previous.VideoCopy {
			continue
		}
		if r.ID == previous.ID && r.Width == previous.Width && r.Height == previous.Height {
			return r
		}
		// A rebuilt base can move when encoder capacity changes. Keep
		// the closest available size and avoid falling back to the WAN floor.
		if !IsVelaAdaptiveFloor(r) && r.Width <= previous.Width && r.Height <= previous.Height &&
			r.Width*r.Height > nearest.Width*nearest.Height {
			nearest = r
		}
	}
	return nearest
}

func (s *Session) PreferredOpeningRenditionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.preferredOpeningRendition
}

// AdaptiveOpeningRungs orders the rendition the client should request first,
// whose first entry is the highest negotiated variant.
// When an encode is required, same-range HDR starts use a smaller rendition
// to reduce startup work while keeping the negotiated picture format.
func AdaptiveOpeningRungs(rungs []core.HLSRung) []core.HLSRung {
	if len(rungs) < 2 {
		return rungs
	}
	top := rungs[0]
	lowest, opening := -1, -1
	for i, r := range rungs {
		if r.Bandwidth <= 0 || IsVelaAdaptiveFloor(r) || (top.DynamicRange != "" && top.DynamicRange != rangeSDR &&
			(r.DynamicRange != top.DynamicRange || r.Codec != top.Codec)) {
			continue
		}
		if lowest < 0 || r.Bandwidth < rungs[lowest].Bandwidth {
			lowest = i
		}
		if r.Height > 0 && r.Height <= 720 && (opening < 0 || r.Height > rungs[opening].Height ||
			r.Height == rungs[opening].Height && r.Bandwidth > rungs[opening].Bandwidth) {
			opening = i
		}
	}
	if opening < 0 {
		opening = lowest
	}
	if opening <= 0 {
		return rungs
	}
	ordered := slices.Clone(rungs)
	copy(ordered[1:opening+1], rungs[:opening])
	ordered[0] = rungs[opening]
	return ordered
}

func adaptiveTracksMatch(variant, primary rung) bool {
	d, base := variant.decision, primary.decision
	if d.Container != base.Container || d.AudioStream != base.AudioStream ||
		!slices.Equal(d.AudioFilters, base.AudioFilters) || d.SubtitleStream != base.SubtitleStream ||
		d.BurnSubtitles != base.BurnSubtitles || d.AudioCodec != base.AudioCodec || d.AudioCopy != base.AudioCopy ||
		d.AudioChannels != base.AudioChannels || d.AudioSampleRate != base.AudioSampleRate {
		return false
	}
	return d.AudioBitrateKbps == base.AudioBitrateKbps || (variant.adaptiveAudio && !d.AudioCopy)
}

// Use the best eligible encode as the base before authoring a new encode clock.
func adaptiveEncodedTop(info core.MediaInfo, rungs []rung, cap int) int {
	best := 0
	if len(rungs) < 2 {
		return best
	}
	base := rungs[0]
	_, _, codec, dr := qualityMetadata(info, base)
	for n, r := range rungs[1:] {
		_, _, family, videoRange := qualityMetadata(info, r)
		if r.outsideRealtimeLadder || r.decision.VideoCopy || family != codec || videoRange != dr || !adaptiveTracksMatch(r, base) ||
			(cap > 0 && r.peakKbps > cap) {
			continue
		}
		if best == 0 || r.width*r.height > rungs[best].width*rungs[best].height ||
			(r.width*r.height == rungs[best].width*rungs[best].height && r.peakKbps > rungs[best].peakKbps) {
			best = n + 1
		}
	}
	return best
}

// adaptiveBaseSizeLocked reports the base geometry after a runtime capacity
// change. The base URL stays valid across a supported encoder downshift.
func (s *Session) adaptiveBaseSizeLocked() (width, height int) {
	base := s.rungs[0]
	width, height = base.width, base.height
	if base.decision.VideoCopy {
		return width, height
	}
	if d, ok := s.capacityDecisions[0]; ok {
		return decisionOutputSize(s.info.Video(), d)
	}
	if base.decision.ToneMap && s.toneMapRunHeight > 0 {
		d := base.decision
		d.MaxHeight = s.toneMapRunHeight
		return decisionOutputSize(s.info.Video(), d)
	}
	return width, height
}

// Each variant has its own encoder decision. The base's selected size and
// the tone-map speed estimate describe startup quality, not what another
// rendition's graph can produce.
func (s *Session) adaptiveRungAdmittedLocked(t int) bool {
	r := s.rungs[t]
	if r.outsideRealtimeLadder {
		return false
	}
	if t == 0 || r.decision.VideoCopy {
		return true
	}
	if d, ok := s.capacityDecisions[s.videoTrackForRung(t)]; ok {
		_, h := decisionOutputSize(s.info.Video(), d)
		if h > 0 && r.height > h {
			return false // This track has itself downshifted.
		}
	}
	if !r.decision.ToneMap || s.m == nil {
		return true
	}

	st := s.hardware()
	spec := runSpec{Info: s.info, Decision: r.decision, Protocol: core.ProtocolHLS, AdaptiveHLS: s.adaptiveHLS}
	for _, device := range st.devices() {
		spec.Accel, spec.Features = device.hw, s.featuresForLocked(device)
		if (!s.m.opts.hardwareOnly || spec.usesHW()) && graphFailure(spec) == nil {
			return true
		}
	}
	spec.Accel, spec.Features = core.HWAccel{Name: AccelNone}, s.featuresForLocked(st)
	return !s.m.opts.hardwareOnly && graphFailure(spec) == nil
}

func (s *Session) rungWithinAdaptiveCapLocked(t int) bool {
	if !s.adaptiveHLS {
		return true
	}
	r := s.rungs[t]
	if s.failedRungs[t] || (s.adaptiveExcludeCopy && r.decision.VideoCopy) {
		return false
	}
	if s.adaptiveMaxKbps <= 0 || s.rungPeakKbpsLocked(t) <= s.adaptiveMaxKbps {
		return true
	}
	if r.decision.VideoCopy {
		return false
	}
	// Delivery must honor the same above-cap fallback as the master.
	rungs, _ := s.adaptiveRungsLocked()
	return len(rungs) == 1 && rungs[0].ID == r.id
}

// adaptiveCopyIndex requires a known opening cut and an index reaching the
// tail. A short probe of a long title is evidence only for the ordinary
// remux path. A sparse or inaccurate index cannot define an ABR clock.
func adaptiveCopyIndex(info core.MediaInfo, base, next, segment time.Duration) bool {
	if next <= base || next-base > 3*segment || info.Duration <= next {
		return false
	}
	keys := info.Keyframes
	i := sort.Search(len(keys), func(i int) bool { return keys[i].Time >= next-time.Millisecond })
	if i >= len(keys) || keys[i].Time > next+time.Millisecond {
		return false
	}
	previous := keys[i].Time
	for _, k := range keys[i+1:] {
		if k.Time <= previous || k.Time-previous > 3*segment {
			return false
		}
		previous = k.Time
	}
	return previous < info.Duration && info.Duration-previous <= 3*segment
}

// Main-tier limits from ITU-T H.265 Annex A.
var adaptiveHEVCLevels = [...]struct {
	id, picture, kbps int
	samples           float64
}{
	{60, 122880, 1500, 3686400},
	{63, 245760, 3000, 7372800},
	{90, 552960, 6000, 16588800},
	{93, 983040, 10000, 33177600},
	{120, 2228224, 12000, 66846720},
	{123, 2228224, 20000, 133693440},
	{150, 8912896, 25000, 267386880},
	{153, 8912896, 40000, 534773760},
	{156, 8912896, 60000, 1069547520},
	{180, 35651584, 60000, 1069547520},
	{183, 35651584, 120000, 2139095040},
	{186, 35651584, 240000, 4278190080},
}

// Choose a Main-tier level that fits the picture, sample rate and video peak.
func adaptiveHEVCLevel(r rung, fps float64) int {
	picture := r.width * r.height
	side := max(r.width, r.height)
	for _, l := range adaptiveHEVCLevels {
		if picture <= l.picture && side*side <= 8*l.picture && float64(picture)*fps <= l.samples && r.peakKbps <= l.kbps {
			return l.id
		}
	}
	return 0
}

// Cache the declaration when authoring the rung. A profile 7 HDR10 encode
// can refine its declaration from the first init it publishes.
func setAdaptiveRungCodecs(info core.MediaInfo, r *rung, v *core.StreamInfo, encoder string, adaptive bool) {
	if r.decision.VideoCopy {
		if v.CodecString != "" && !r.decision.StripDolbyVision && !r.decision.ConvertDolbyVision {
			setRungVideoCodec(r, v.CodecString)
		}
		return
	}
	switch r.decision.VideoCodec {
	case "h264":
		if r.decision.H264Level == 0 {
			if level := H264HighLevel(r.width, r.height, v.FrameRate, r.peakKbps, 4); level > 0 {
				// 3.0 is the lowest High level shared with VideoToolbox.
				r.decision.H264Level = max(30, level)
			}
		}
		r.codecs = rungCodecs(info, r.decision, r.height)
	case "hevc":
		constraint := hevcEncoderConstraint(encoder)
		if adaptive && r.decision.Container == ContainerFMP4 {
			constraint = "90" // initCodecConfigLocked clears the optional non-packed assertion
		}
		setAdaptiveHEVCLevel(r, v, constraint)
	}
}

func setRungVideoCodec(r *rung, video string) {
	_, audio, hasAudio := strings.Cut(r.codecs, ",")
	r.codecs = video
	if hasAudio {
		r.codecs += "," + audio
	}
}

// hevcEncoderConstraint is the general constraint byte (progressive,
// interlaced, non-packed, frame-only flags) an HEVC encoder writes into its
// SPS profile_tier_level, so a rung's CODECS match its parameter sets:
// VAAPI and VideoToolbox set non_packed_constraint_flag (0xB0); libx265
// clears it (0x90). Other encoders keep 0x90.
func hevcEncoderConstraint(encoder string) string {
	switch encoder {
	case "hevc_vaapi", "hevc_videotoolbox":
		return "B0"
	}
	return "90"
}

func setAdaptiveHEVCLevel(r *rung, v *core.StreamInfo, constraint string) {
	if r.decision.VideoCopy || r.decision.VideoCodec != "hevc" || v.FrameRate <= 0 {
		return
	}
	level := adaptiveHEVCLevel(*r, v.FrameRate)
	if level == 0 {
		return
	}
	r.hevcLevel = level
	var video string
	if keepsHDR(v) && !r.decision.ToneMap {
		video = fmt.Sprintf("hvc1.2.4.L%d.%s", level, constraint)
	} else {
		video = fmt.Sprintf("hvc1.1.6.L%d.%s", level, constraint)
	}
	setRungVideoCodec(r, video)
}

// hlsPeakWindowLocked is the shortest peak measurement window of any segment
// in the session. Declared peaks must hold for all of them.
func (s *Session) hlsPeakWindowLocked() time.Duration {
	return s.hlsRunPeakWindowLocked(0)
}

// velaOpeningEndLocked is the first segment after Vela's short opening cuts,
// whose own peaks are bounded segment by segment; 0 without them.
func (s *Session) velaOpeningEndLocked() int {
	if s.velaOpening == nil || s.plan == nil || !s.plan.shortOpening || s.decision.VideoCopy {
		return 0
	}
	return s.plan.openingSegs
}

// hlsRunPeakWindowLocked is the shortest RFC8216 peak measurement window
// among the segments a run starting at seg produces. Only the half-second
// opening cuts need the half-second window; a run after them gets the
// steady window, and with it a higher rate under the same declared peak.
func (s *Session) hlsRunPeakWindowLocked(seg int) time.Duration {
	if seg < s.velaOpeningEndLocked() {
		return min(500*time.Millisecond, s.plan.Dur(0))
	}
	target := s.segDur
	if s.plan != nil {
		target = s.plan.TargetDuration()
	}
	if target <= 0 {
		target = DefaultSegmentDuration
	}
	return ((target + time.Second - 1) / time.Second * time.Second) / 2
}

// A switching ladder declares a fixed peak for each rendition. Changing
// the client cap filters those declarations, including the lowest-rung
// fallback. A standalone encode can use the full VBR reservoir.
func (s *Session) hasAdaptiveLadderBudget() bool {
	return s.adaptiveHLS && (len(s.rungs) > 1 || s.velaOpening != nil)
}

func (s *Session) adaptivePeakBudgetLocked(t int, window time.Duration) int {
	r := s.rungs[t]
	if s.hasAdaptiveLadderBudget() {
		return r.peakKbps
	}
	peak := encodedHLSPeakKbps(s.info, r.decision, rateControl{}, window)
	if cap := s.adaptiveMaxKbps; cap > 0 {
		peak = min(peak, max(cap, r.peakKbps))
	}
	return peak
}

func (s *Session) rungPeakKbpsLocked(t int) int {
	r := s.rungs[t]
	peak := r.peakKbps
	if s.boundedHLSVideo(r.decision) {
		window := s.hlsPeakWindowLocked()
		switch {
		case s.velaRungSwitch && velaFloorDecision(s.info, r.decision):
			rate := boundedHLSRate(s.info, r.decision, rateControl{}, peak, window)
			if rate.TargetKbps > 0 {
				rate = velaFloorRate(s.info, r.decision, rate)
				peak = encodedHLSPeakKbps(s.info, r.decision, rate, window)
			}
		case s.adaptiveHLS && !s.hasAdaptiveLadderBudget():
			rate := adaptiveHLSRate(s.info, r.decision, rateControl{}, s.adaptivePeakBudgetLocked(t, window), window)
			peak = encodedHLSPeakKbps(s.info, r.decision, rate, window)
		}
	}
	if !s.isDASH() && t == 0 && s.plan != nil && s.plan.rampSegs > 0 && s.rampTranscodesLocked() {
		peak = max(peak, encodedHLSPeakKbps(s.info, fastStartDecision(r.decision, s.info, s.adapt), rateControl{}, s.hlsPeakWindowLocked()))
	}
	return peak
}

// ServeRungPlaylist implements core.HLSLadderSession.
func (s *Session) ServeRungPlaylist(w http.ResponseWriter, r *http.Request, rungID string) {
	started := time.Now()
	if s.isDASH() {
		s.ServeManifest(w, r)
		return
	}
	s.mu.Lock()
	t := s.rungTrack(rungID)
	if t >= 0 && (s.closed && s.fixedVelaQuality() || !s.allowsFixedVelaTrack(t)) {
		s.mu.Unlock()
		s.writeMediaStartError(w, "playlist", t, InitSegment, errStartInterrupted)
		return
	}
	if t < 0 || s.closed || !s.rungWithinAdaptiveCapLocked(t) {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	s.touchPlaylistLocked()
	s.mu.Unlock()
	if err := s.awaitLiveTarget(r.Context(), t); err != nil {
		http.Error(w, "live playlist unavailable", http.StatusServiceUnavailable)
		return
	}
	s.mu.Lock()
	if s.inputRecoveryPending {
		waitCtx, cancel := context.WithTimeout(r.Context(), s.mediaPublicationWaitLocked())
		err := s.waitHLSHeaderRecoveryLocked(waitCtx)
		cancel()
		if err != nil {
			s.mu.Unlock()
			s.writeMediaWaitError(w, "playlist", t, InitSegment, err)
			return
		}
	}

	if s.closed && s.fixedVelaQuality() || !s.allowsFixedVelaTrack(t) {
		s.mu.Unlock()
		s.writeMediaStartError(w, "playlist", t, InitSegment, errStartInterrupted)
		return
	}
	if s.closed || s.failedRungs[t] {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	body := s.renderPlaylistLocked(t)
	s.notePlaylistLocked(t, body)
	if r.Method == http.MethodGet {
		s.noteAdvertisedSegmentsLocked(t, body)
		s.noteStartupManifestLocked("hls", started, len(body))
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-cache")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

// ServeRungSegment implements core.HLSLadderSession.
func (s *Session) ServeRungSegment(w http.ResponseWriter, r *http.Request, rungID string, n int) {
	if !s.acceptMediaGeneration(w, r) {
		return
	}
	s.mu.Lock()
	t := s.rungTrack(rungID)
	s.mu.Unlock()
	if t < 0 {
		http.NotFound(w, r)
		return
	}
	if n == InitSegment {
		s.serveInit(w, r, t)
		return
	}
	s.serveSegment(w, r, t, n)
}

// dashRepsLadder plans a DASH session's representations: primary video
// (track 0), audio (track 1), then one video representation per extra
// rung, all $Number$-aligned on the session's segment duration.
func dashRepsLadder(info core.MediaInfo, primary core.Decision, rungs []rung) []dashRep {
	reps := dashReps(info, primary)
	if enhancementSelected(primary) && len(rungs) > 0 {
		for i := range reps {
			if reps[i].Kind == "video" {
				reps[i].Codecs = strings.SplitN(rungs[0].codecs, ",", 2)[0]
			}
		}
	}
	for i := 1; i < len(rungs); i++ {
		sub := dashReps(info, rungs[i].decision)
		for _, r := range sub {
			if r.Kind != "video" {
				continue
			}
			r.ID = dashTrackForRung(i)
			reps = append(reps, r)
		}
	}
	return reps
}

var _ core.HLSLadderSession = (*Session)(nil)
var _ core.GoodputSession = (*Session)(nil)

func (s *Session) fixedVelaQuality() bool {
	return s.fixedVelaTrack.Load() != 0
}

func (s *Session) allowsFixedVelaTrack(track int) bool {
	fixed := s.fixedVelaTrack.Load()
	return fixed == 0 || fixed == int32(track+1)
}

// SetFixedVelaRung commits the selection on the existing segment clock.
func (s *Session) SetFixedVelaRung(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.rungTrack(id)
	if s.closed || t < 0 || s.failedRungs[t] || !s.rungWithinAdaptiveCapLocked(t) {
		return false
	}
	if s.fixedVelaTrack.Load() != int32(t+1) {
		s.fixedVelaTrack.Store(int32(t + 1))
		s.wantTrack = t
		s.fixedVelaMediaStartAt = time.Time{}
		s.broadcastLocked()
	}
	return true
}

// PrepareRung requests the existing ladder's segment.
func (s *Session) PrepareRung(ctx context.Context, id string, position time.Duration) error {
	s.mu.Lock()
	t := s.rungTrack(id)
	n := 0
	if s.plan != nil {
		n = s.plan.IndexAt(position - s.base)
	}
	videoOff := s.videoTranscodingOff() && t >= 0 && t < len(s.rungs) && s.rungs[t].decision.EncodesVideo(s.info)
	if t >= 0 && !videoOff && !s.allowsFixedVelaTrack(t) {
		defer s.mu.Unlock()
		return s.prepareFixedFallbackLocked(ctx, t, n)
	}
	s.mu.Unlock()
	if t < 0 {
		return core.ErrNotAvailable
	}
	if videoOff {
		return ErrVideoTranscodingDisabled
	}
	w := &preparationSink{header: make(http.Header)}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/prepare", nil)
	if err != nil {
		return err
	}
	// A one-byte GET activates the lazy rung and waits for real publication.
	r.Header.Set("Range", "bytes=0-0")
	s.serveSegment(w, r, t, n)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if w.status >= 400 || !w.wrote {
		return core.ErrNotAvailable
	}
	return nil
}

type preparationSink struct {
	header http.Header
	status int
	wrote  bool
}

func (w *preparationSink) Header() http.Header         { return w.header }
func (w *preparationSink) WriteHeader(n int)           { w.status = n; w.wrote = true }
func (w *preparationSink) Write(p []byte) (int, error) { w.wrote = true; return io.Discard.Write(p) }

func (m *Manager) ProactiveFallbackAvailable() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.closed && !m.cfg.VideoTranscodingOff()
}
