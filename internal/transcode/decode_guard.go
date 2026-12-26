package transcode

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const corruptDecodeFallback = "hardware decode produced corrupt frames; retrying with software decode"
const stalledDecodeFallback = "hardware decode stalled; retrying with software decode"

func (m *Manager) guardDecode(spec *runSpec, release string) {
	if release != "" {
		if _, rejected := m.softwareDecodeReleases.Load(release); rejected {
			spec.SoftwareDecode = true
		}
	}
	if spec.Decision.VideoCopy {
		return
	}
	v := spec.Info.Video()
	if v == nil {
		return
	}
	// On a keyframe-aligned TS tune, FFmpeg's VAAPI path parses the
	// headers and skips bad SEI before submitting pictures. The strict
	// SPS check used for client copy is more conservative. Let VAAPI
	// start here and retain the decode watchdog for real picture errors.
	if spec.LiveInput && v.MalformedHEVC && !spec.vaapiLiveOpening() {
		spec.SoftwareDecode = true
	}
	if spec.SoftwareDecode || spec.Accel.Name != AccelVAAPI {
		return
	}
	// The VCN 3 decoder can hang on a UHD Main10 VOD opening even at
	// offset zero. Pick software decode before FFmpeg submits frames.
	// The process watchdog cannot recover a wedged GPU.
	if !spec.LiveInput && isUHDMain10HEVC(v) && spec.Features.drmGraphics(spec.Accel).main10Unsafe() {
		spec.SoftwareDecode = true
		return
	}
	if spec.Start <= 0 || (NormalizeCodec(v.Codec) != "hevc" && v.Codec != "h264") {
		return
	}
	// A VAAPI restart inside a transport-stream GOP hands VCN frames with
	// missing references, which hung an AMD APU. FFmpeg's skip_frame=nokey
	// would discard inter frames for the whole run, so decode these restarts
	// in software. Indexed containers and other accelerators rely on the
	// corruption and stall watchdog instead, so resumes keep hardware decode.
	switch NormalizeContainer(strings.ToLower(spec.Info.Container)) {
	case "mpegts", "m2ts", "ts", "mpeg", "hevc", "h264", "hls":
		spec.SoftwareDecode = true
	}
}

func (s runSpec) vaapiLiveOpening() bool {
	return s.LiveInput && s.Accel.Name == AccelVAAPI && s.Start == 0 &&
		(s.LiveKeyframeInput || s.LiveKeyframeOpening && s.Info.Container == "mpegts")
}

// rememberUnsupportedSource records a hardware decoder's refusal of a source.
// For a source whose chroma was only assumed to be 4:2:0 (its stored facts
// carry codec and bit depth but no pixel format), the refusal most likely
// means 4:2:2 or 4:4:4. It must not withdraw the format verdict that ordinary
// 4:2:0 sources share, so the release alone starts in software from then on.
func (m *Manager) rememberUnsupportedSource(spec runSpec, release string) {
	v := spec.Info.Video()
	if !sourceChromaAssumed(spec.Accel, v) {
		spec.Features.rememberUnsupportedDecode(spec.Accel, v)
		return
	}
	if release != "" {
		m.softwareDecodeReleases.Store(release, struct{}{})
	}
}

func (m *Manager) recordDecodeFallback(log *slog.Logger, spec runSpec, session, release, reason, line string) {
	if release != "" {
		m.softwareDecodeReleases.Store(release, struct{}{})
	}
	log.Info("switching to software decode", "session", session, "release", release, "reason", reason, "line", line)
	m.emitTranscodeFallback(session, spec.Accel.Name, "software_decode", reason)
}

// A pipe writer can run before Start returns and must never wait for the
// process or take a session lock. Closing ready hands off the first match.
type decodeCorruption struct {
	once  sync.Once
	ready chan struct{}
	line  string
}

func newDecodeCorruption() *decodeCorruption {
	return &decodeCorruption{ready: make(chan struct{})}
}

func (d *decodeCorruption) observe(line string) {
	if corruptHardwareDecodeLine(line) {
		d.once.Do(func() {
			d.line = line
			close(d.ready)
		})
	}
}

func (d *decodeCorruption) trigger() string {
	select {
	case <-d.ready:
		return d.line
	default:
		return ""
	}
}

func corruptHardwareDecodeLine(line string) bool {
	l := strings.ToLower(line)
	if strings.Contains(l, "error during qsv decoding") &&
		(strings.Contains(l, "gpu hang") || strings.Contains(l, "mfx_err_gpu_hang") || strings.Contains(l, "(-21)")) {
		return true
	}
	if strings.Contains(l, "could not find ref with poc") ||
		strings.Contains(l, "error constructing the frame rps") ||
		strings.Contains(l, "first slice in a frame missing") ||
		undecodableSliceNALU(l) ||
		strings.Contains(l, "hardware accelerator failed") {
		return true
	}
	// Require decode context for surface errors. Scaling and hardware
	// encoding can also fail on a VAAPI surface.
	decoder := strings.Contains(l, "[hevc @") || strings.Contains(l, "[h264 @") || strings.Contains(l, "/hevc @") ||
		strings.Contains(l, "/h264 @") || strings.Contains(l, "vaapi_decode") || strings.Contains(l, "failed to decode")
	return decoder && (strings.Contains(l, "failed to") && strings.Contains(l, "surface") ||
		strings.Contains(l, "failed to issue decode") || strings.Contains(l, "picture decode") ||
		strings.Contains(l, "failed to upload decode") || strings.Contains(l, "failed to upload slices"))
}

// HEVC types 32 and up are parameter sets and SEI, not picture data.
// Software decoders log the same skip for them on live channels.
func undecodableSliceNALU(l string) bool {
	_, rest, ok := strings.Cut(l, "skipping invalid undecodable nalu:")
	if !ok {
		return false
	}
	n, err := strconv.Atoi(strings.TrimSpace(rest))
	return err != nil || n < 32
}

// The watcher calls this once for the current run or its handoff predecessor.
// A predecessor still needs to be stopped, but finish only retries the current run.
func (s *Session) fallbackDecodeLocked(r *run, reason, line string) bool {
	if s.closed || r.finished || r.stopped || r.decodeFallback != "" || (s.cur != r && s.handoff != r) {
		return false
	}
	r.decodeFallback = reason
	if !s.measuredArchive && s.m.tryAlternateDecode(s.hardware(), &s.gpuFailover, r.spec, s.id) {
		return true
	}
	s.softwareDecode = true
	s.m.recordDecodeFallback(s.log, r.spec, s.id, r.releaseID, reason, line)
	return true
}

func hasHardwareDecode(args []string) bool {
	i := slices.Index(args, "-hwaccel")
	return i >= 0 && i+1 < len(args) && args[i+1] != "none"
}

// An owned relay can splice a lower-resolution encode with a new init.
// Scale software-decoded UHD frames early, before upload and encode, to
// reduce downstream work. Full-resolution HEVC decode itself still costs CPU.
func boundLiveSoftwareDecode(spec *runSpec, args []string) bool {
	v := spec.Info.Video()
	if v == nil || NormalizeCodec(v.Codec) != "hevc" || (v.Height < 2160 && v.Width < 3840) ||
		!spec.Decision.EncodesVideo(spec.Info) || hasHardwareDecode(args) {
		return false
	}
	spec.SoftwareDecode = true
	if spec.Decision.MaxHeight > 0 && spec.Decision.MaxHeight <= 720 {
		return false
	}
	spec.Decision.MaxHeight = 720
	spec.Decision.BitrateKbps = min(spec.Decision.BitrateKbps, bitrateCeiling(720, spec.Decision.VideoCodec))
	return true
}

// Locally readable files have no network producer to starve. For network
// inputs use actual delivery when the lease can report it.
type decodeInput struct {
	local bool
	lease interface{ EncoderInputFlowingSince(time.Time) bool }
}

func trackDecodeInput(input string, lease core.EncoderInputLease) decodeInput {
	if isNetworkURL(input) {
		flow, _ := lease.(interface{ EncoderInputFlowingSince(time.Time) bool })
		return decodeInput{lease: flow}
	}
	stat, err := os.Stat(input)
	return decodeInput{local: err == nil && stat.Mode().IsRegular()}
}

// consumedInput tracks completed source writes only: a text-burn preload
// counts as alive while the encoder keeps reading, never on a held write.
type consumedInput struct {
	lease interface{ EncoderInputWroteSince(time.Time) bool }
}

func trackConsumedInput(input string, lease core.EncoderInputLease) consumedInput {
	if !isNetworkURL(input) {
		return consumedInput{}
	}
	wrote, _ := lease.(interface{ EncoderInputWroteSince(time.Time) bool })
	return consumedInput{lease: wrote}
}

func (in consumedInput) flowing(now, started time.Time, timeout time.Duration) bool {
	since := now.Add(-timeout / 2)
	if started.After(since) {
		since = started
	}
	return in.lease != nil && in.lease.EncoderInputWroteSince(since)
}

func (in decodeInput) flowing(now time.Time, timeout time.Duration) bool {
	return in.local || (in.lease != nil && in.lease.EncoderInputFlowingSince(now.Add(-timeout/2)))
}

// A waiting pipe reader distinguishes missing output from backpressure due
// to a slow player. Progressive output cannot restart inside the same response
// once its headers and muxed media have been sent.
type decodePipeReader struct {
	*io.PipeReader
	waitSince atomic.Int64
	started   atomic.Bool
}

func (r *decodePipeReader) Read(p []byte) (int, error) {
	r.waitSince.Store(time.Now().UnixNano())
	n, err := r.PipeReader.Read(p)
	r.waitSince.Store(0)
	if n > 0 {
		r.started.Store(true)
	}
	return n, err
}

func watchHTTPDecode(proc Process, reader *decodePipeReader, corruption *decodeCorruption, input decodeInput, timeout time.Duration, stderr *tailBuffer) <-chan string {
	done := make(chan string, 1)
	var tick <-chan time.Time
	var ticker *time.Ticker
	if timeout > 0 {
		ticker = time.NewTicker(min(time.Second, timeout))
		tick = ticker.C
	}
	go func() {
		if ticker != nil {
			defer ticker.Stop()
		}
		for {
			select {
			case <-proc.Done():
				reason := ""
				if corruption.trigger() != "" {
					reason = corruptDecodeFallback
				}
				done <- reason
				return
			case <-corruption.ready:
				_ = reader.CloseWithError(errors.New(corruptDecodeFallback))
				proc.Stop()
				done <- corruptDecodeFallback
				return
			case now := <-tick:
				since := reader.waitSince.Load()
				if since == 0 || now.Sub(time.Unix(0, since)) < timeout {
					continue
				}
				flowing := input.flowing(now, timeout)
				if !flowing && reader.started.Load() {
					continue
				}
				if !unsupportedHardwareDecode(stderr.String()) {
					coolDownHardwareProcess(proc)
				}
				_ = reader.CloseWithError(errors.New("transcode: HTTP encoder stalled"))
				proc.Stop()
				reason := ""
				if flowing {
					reason = stalledDecodeFallback
				}
				if corruption.trigger() != "" {
					reason = corruptDecodeFallback
				}
				done <- reason
				return
			}
		}
	}()
	return done
}
