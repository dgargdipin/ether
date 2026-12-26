package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

var ErrDownloadPreempted = errors.New("download encoder yielded to playback")

func (d *DownloadRemuxer) ExplicitAvailable() bool {
	return !d.m.videoTranscodingOffFor(d.m.hardware())
}

// ExplicitVariants uses the playback quality menu with the device's offline
// decoders and the MP4 muxer's supported output families.
func (d *DownloadRemuxer) ExplicitVariants(info core.MediaInfo, caps core.ClientCaps, offline interface {
	Valid() bool
	SupportsVideo(core.MediaInfo) bool
	SupportsAudio(string) bool
}) []core.QualityVariant {
	if !d.ExplicitAvailable() || caps.NoVideoTranscode || !offline.Valid() || info.Estimated || info.Video() == nil {
		return nil
	}
	caps.VideoCodecs = nil
	for _, codec := range []string{"h264", "hevc"} {
		if offline.SupportsVideo(core.MediaInfo{Container: "mp4", Streams: []core.StreamInfo{{Type: "video", Codec: codec}}}) {
			caps.VideoCodecs = append(caps.VideoCodecs, codec)
		}
	}
	hw := d.m.hardware()
	base := core.Decision{AudioStream: -1, SubtitleStream: -1}
	if audio := pickAudio(info, -1); audio != nil {
		for _, codec := range []string{"aac", "ac3"} {
			if offline.SupportsAudio(codec) {
				base.AudioCodec = codec
				break
			}
		}
		if base.AudioCodec == "" {
			return nil
		}
		base.AudioStream = audio.Index
		base.AudioChannels = min(2, max(1, audio.Channels))
		base.AudioSampleRate = 48000
		base.AudioBitrateKbps = 192
	}
	var variants []core.QualityVariant
	support := QualitySupport{DolbyVision5: hw.feat.hasFilter("tonemapx")}
	for _, device := range hw.devices() {
		feat := device.feat
		feat.openCL = nil
		_, hardware := videoEncoder("hevc", device.hw, feat)
		support.HEVC = support.HEVC || hardware || feat.hasEncoder("libx265")
		support.ToneMap = support.ToneMap || len(toneMapPaths(feat, device.hw)) > 0 || feat.vaapiToneMap != nil
	}
	// Build each declared codec's menu independently. This preserves the
	// playback ladder and puts mobile-compatible AVC choices ahead of HEVC.
	for _, codec := range caps.VideoCodecs {
		target := caps
		target.VideoCodecs = []string{codec}
		menu, _ := VelaQualityVariants(info, base, target, 0, caps.MaxHeight, caps.MaxBitrateKbps, support)
		for _, q := range menu {
			if codec == "h264" && (len(caps.VideoProfiles[codec]) > 0 || caps.VideoLevels[codec] > 0) {
				if profiles := caps.VideoProfiles[codec]; len(profiles) > 0 &&
					!slices.ContainsFunc(profiles, func(p string) bool { return strings.EqualFold(p, "high") }) {
					continue
				}
				fps := info.Video().FrameRate
				level := H264HighLevel(q.Rung.Width, q.Rung.Height, fps, q.Rung.Bandwidth/1000, 4)
				if level <= 0 || caps.VideoLevels[codec] > 0 && level > caps.VideoLevels[codec] {
					continue
				}
				q.Decision.H264Level, q.Decision.H264FrameRate = level, fps
				q.Decision.StartupAVC = true
			}
			if len(explicitRoutes(hw, "", info, q, true)) > 0 {
				variants = append(variants, q)
			}
		}
	}
	return variants
}

func explicitRoutes(hw *hardwareState, input string, info core.MediaInfo, q core.QualityVariant, planning bool) []runSpec {
	var routes []runSpec
	decision := q.Decision
	decision.Container = ContainerFMP4
	add := func(accel core.HWAccel, feat features) {
		spec := runSpec{Input: input, Info: info, Decision: decision, Accel: accel, Features: feat, SoftwareDecode: planning}
		if planning {
			// Discovery can use the verified filter inventory without probing
			// or calibrating a source-specific hardware decode path.
			spec.Features.decode = nil
			spec.Features.openCL = nil
		}
		enc, hardware := spec.videoEncoder()
		if !strings.HasPrefix(enc, q.Rung.Codec+"_") && !(q.Rung.Codec == "h264" && enc == "libx264") &&
			!(q.Rung.Codec == "hevc" && enc == "libx265") {
			return
		}
		if !hardware && !feat.hasEncoder(enc) || spec.Accel.Name != "" && !spec.usesHardwarePipeline() {
			return
		}
		if graphFailure(spec) == nil {
			routes = append(routes, spec)
		}
	}
	for _, device := range hw.devices() {
		if device.hw.Name != "" && device.hw.Name != AccelNone {
			add(device.hw, device.feat)
		}
	}
	add(core.HWAccel{}, hw.feat)
	return routes
}

// ExplicitDownload writes exactly the selected quality to a preallocated
// staging location. Existing remux callers retain their source fallback.
func (d *DownloadRemuxer) ExplicitDownload(ctx context.Context, req core.DownloadRemuxRequest, q core.QualityVariant, path string, maxBytes int64, phase func(string) error, progress func(float64)) (*core.MediaInfo, error) {
	if !d.ExplicitAvailable() || req.Caps.NoVideoTranscode {
		return nil, ErrVideoTranscodingDisabled
	}
	select {
	case d.sem <- struct{}{}:
		defer func() { <-d.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release, err := d.acquireViewerEncode(ctx, req.ViewerID)
	if err != nil {
		return nil, err
	}
	defer release()

	jobCtx, slot, err := d.m.AcquireTranscodeSlot(ctx, SlotBackground)
	if err != nil {
		return nil, err
	}
	defer slot()
	hw := d.m.hardware()
	routes := explicitRoutes(hw, req.InputURL, req.Info, q, false)
	if len(routes) == 0 {
		return nil, core.ErrDownloadNeedsTranscode
	}
	if err := phase("encoding"); err != nil {
		return nil, err
	}
	run := func(spec runSpec) error {
		args := downloadConvertArgs(spec, path)
		for n := 0; n+1 < len(args); n++ {
			if args[n] == "-map_chapters" {
				args[n+1] = "0"
			}
		}
		for _, sub := range req.Info.Streams {
			if sub.Type == "subtitle" && !sub.External && IsTextSubtitle(sub.Codec) {
				args = downloadTextArgs(args, req.Info, sub.Index, path)
				break
			}
		}
		// Allow room in the reservation for the last muxed packets and moov.
		args = append(args[:len(args)-1], "-fs", strconv.FormatInt(maxBytes-(1<<20), 10), path)
		cmd := Command{Path: hw.ffmpeg, Args: args, Stderr: io.Discard, hardwareDevice: hw.hw.Device, hardwareLoad: spec.hardwareLoad()}
		if progress != nil && req.Info.Duration > 0 {
			cmd.Stdout = &progressWriter{dur: req.Info.Duration, fn: progress}
		}
		return d.runDownloadWatched(jobCtx, cmd, path, func(size int64) error {
			if size > maxBytes {
				return core.ErrDownloadBudget
			}
			return nil
		})
	}
	for _, spec := range routes {
		err = run(spec)
		if errors.Is(err, errVAAPIUHDDecodeBusy) {
			spec.SoftwareDecode = true
			err = run(spec)
		}
		if err == nil || jobCtx.Err() != nil {
			break
		}
	}
	if jobCtx.Err() != nil && ctx.Err() == nil || errors.Is(err, errHardwareCapacity) || errors.Is(err, errSoftwareEncoderBusy) {
		return nil, ErrDownloadPreempted
	}
	if err != nil {
		return nil, err
	}
	slot()
	if err := phase("finalizing"); err != nil {
		return nil, err
	}
	out, err := d.m.Probe(ctx, path)
	if err != nil {
		return nil, err
	}
	v, a := out.Video(), pickAudio(*out, -1)
	if v == nil || v.Codec != q.Rung.Codec || v.Width != q.Rung.Width || v.Height != q.Rung.Height ||
		encodedRange(v) != q.Rung.DynamicRange || (q.Decision.AudioCodec != "" && (a == nil || a.Codec != q.Decision.AudioCodec)) {
		return nil, fmt.Errorf("download: finished file does not match selected quality")
	}
	if out.Duration <= 0 || req.Info.Duration > 0 && out.Duration+max(time.Second, req.Info.Duration/1000) < req.Info.Duration {
		return nil, core.ErrDownloadBudget
	}
	return out, nil
}
