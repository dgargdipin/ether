package transcode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestUnprovenVAAPI4KToneMapStartsAt720p(t *testing.T) {
	// FraMeSToR DV profile 7 decodes from its HDR10 base layer. The
	// requested H.264 output requires SDR.
	info := core.MediaInfo{
		Container: "mkv",
		Streams: []core.StreamInfo{
			{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, DolbyVision: true, DolbyVisionProfile: 7},
			{Index: 1, Type: "audio", Codec: "truehd", Channels: 8},
		},
	}
	caps := core.ClientCaps{
		HDR10:     true,
		MaxHeight: 1080, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"},
		HLSContainers: []string{"mpegts"}, TranscodeVideoCodecs: []string{"h264"},
	}
	opts := core.DecideOptions{
		DirectStream: true, MaxHeight: 1080, AudioStream: 1, SubtitleStream: -1,
		Protocol: core.ProtocolHLS,
	}
	key := vaapiSpeedKey{
		vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"},
		input:        2160, output: 1080,
	}
	for _, tc := range []struct {
		name     string
		result   *vaapiSpeedResult
		protocol string
		want     int
	}{
		{name: "cold", want: 720},
		{name: "failed calibration", result: &vaapiSpeedResult{}, want: 720},
		{name: "rc6 repeat", result: &vaapiSpeedResult{method: vaapiToneVulkanVPP, cpu: 0.97764, gpu: 1.03058}, want: 720},
		{name: "fast CPU", result: &vaapiSpeedResult{cpu: 1.8}, want: 1080},
		{name: "fast GPU", result: &vaapiSpeedResult{method: vaapiToneVulkanVPP, cpu: 0.98, gpu: 1.6}, want: 1080},
		{name: "progressive", protocol: core.ProtocolHTTP, want: 720},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manager{}
			st := &hardwareState{
				hw: core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD128", Encoders: []string{"h264_vaapi"}},
				feat: features{
					encoders: map[string]bool{"h264_vaapi": true},
					filters:  map[string]bool{"tonemapx": true, "scale_vaapi": true},
				},
			}
			st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
			m.state.Store(st)
			t.Cleanup(st.vaapiSpeed.close)
			if tc.result != nil {
				done := make(chan struct{})
				close(done)
				st.vaapiSpeed.runs[key] = &vaapiSpeedEntry{done: done, result: *tc.result}
			}
			request := opts
			if tc.protocol != "" {
				request.Protocol = tc.protocol
			}
			d := m.Decide(info, caps, request)
			if !d.ToneMap || d.MaxHeight != tc.want {
				t.Fatalf("got tone-map=%v at %dp, want tone-map at %dp (%s)", d.ToneMap, d.MaxHeight, tc.want, d.Reason)
			}
			wantCode, wantReason := "encoder_tonemap_calibration_pending", "tone-map speed at higher quality has not been confirmed yet"
			if tc.result != nil && (tc.result.cpu > 0 || tc.result.gpu > 0) {
				wantCode, wantReason = ReasonEncoderToneMapCapacity, "server encoder capacity"
			}
			if tc.want == 720 && (d.ReasonCode != wantCode || !strings.Contains(d.Reason, wantReason)) {
				t.Fatalf("server-limited tone map lacked its delivery reason: %+v", d)
			}
			if tc.want == 1080 && d.ReasonCode != "" {
				t.Fatalf("proven 1080p tone map got a capacity warning: %+v", d)
			}
			t.Logf("tone-map rung %dp", d.MaxHeight)
		})
	}
}

func TestVAAPICalibrationLogsFailureOncePerKey(t *testing.T) {
	var logs bytes.Buffer
	calls := 0
	m := (&Manager{
		tempDir: t.TempDir(),
		log:     slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
		runner: sourceProbeTestRunner{run: func(context.Context, Command) error {
			calls++
			return errors.New("sample encoder failed")
		}},
	}).setTestState(hardwareState{
		feat: features{vaapiToneMap: func(vaapiToneKey) vaapiToneMethod { return "" }},
	})
	cache := newVAAPISpeedCache(m)
	t.Cleanup(cache.close)
	key := vaapiSpeedKey{
		vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"},
		input:        2160, output: 1080,
	}
	_, done := cache.demand(key)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("calibration did not finish")
	}
	result, again := cache.demand(key)
	if again != done || result.cpu != 0 || result.gpu != 0 || calls != 1 {
		t.Fatalf("failure was not cached for this key: result=%+v calls=%d", result, calls)
	}
	got := logs.String()
	if strings.Count(got, "level=WARN") != 1 || !strings.Contains(got, "generate HDR sample") || !strings.Contains(got, "sample encoder failed") {
		t.Fatalf("wanted one warning with the failing step and error, got %q", got)
	}
}

func TestLiveSDRCalibrationReusesStoredHardwareResult(t *testing.T) {
	m := &Manager{tempDir: t.TempDir(), log: slog.New(slog.DiscardHandler)}
	m.opts.decodeDB = store.OpenTest(t)
	var runs int
	m.runner = sourceProbeTestRunner{run: func(_ context.Context, cmd Command) error {
		runs++
		if cmd.Path == "ffprobe" {
			_, err := io.WriteString(cmd.Stdout, "yuv420p,tv,bt709,bt709,bt709\n")
			return err
		}
		if cmd.Stdout != nil {
			mustContain(t, cmd.Args, "scale_vaapi=w=1920:h=1080:format=p010le", "-bf 0")
			fps := "64.00"
			if strings.Contains(strings.Join(cmd.Args, " "), "libplacebo=") {
				fps = "75.00"
			}
			_, err := io.WriteString(cmd.Stdout, "frame=150\nfps="+fps+"\nprogress=end\n")
			return err
		}
		return nil
	}}
	st := &hardwareState{
		ffprobe: "ffprobe",
		hw:      core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"}},
		feat: features{
			filters:  map[string]bool{"tonemapx": true, "scale_vaapi": true, "libplacebo": true, "hwdownload": true, "hwupload": true},
			hwaccels: map[string]bool{"vulkan": true},
		},
	}
	for _, tc := range []struct {
		identity string
		runs     int
	}{
		{"gpu-driver-kernel-ffmpeg", 6},
		{"gpu-driver-kernel-ffmpeg", 6},
		{"gpu-newDriver-kernel-ffmpeg", 12},
	} {
		cache := newVAAPISpeedCacheFor(m, st)
		result, ok := cache.prepareLiveSDRForIdentity(t.Context(), tc.identity)
		cache.close()
		choice := result.choose(1080, false, 0, 0)
		if runs != tc.runs || !ok || !result.cpuScale || result.cpu != 1.28 || result.gpu != 1.5 ||
			choice.Route != "gpu" || choice.method != vaapiToneVulkanVPP {
			t.Fatalf("identity %q: want %d total runs and fastest qualified Vulkan route, got %d and %+v (known %t)", tc.identity, tc.runs, runs, result, ok)
		}
	}
}

func TestVAAPICalibrationYieldsToPlaybackEncode(t *testing.T) {
	started := make(chan struct{}, 2)
	canceled := make(chan struct{}, 2)
	canDrain := make(chan struct{})
	allowDrain := sync.OnceFunc(func() { close(canDrain) })
	m := (&Manager{
		tempDir: t.TempDir(),
		log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		runner: sourceProbeTestRunner{run: func(ctx context.Context, _ Command) error {
			started <- struct{}{}
			<-ctx.Done()
			canceled <- struct{}{}
			<-canDrain
			return ctx.Err()
		}},
	}).setTestState(hardwareState{
		feat: features{vaapiToneMap: func(vaapiToneKey) vaapiToneMethod { return "" }},
	})
	cache := newVAAPISpeedCache(m)
	t.Cleanup(cache.close)
	defer allowDrain()
	key := vaapiSpeedKey{
		vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"},
		input:        2160, output: 1080,
	}
	life := &encoderLifetime{m: m}
	finish := func(work []*encoderWork) {
		for _, item := range work {
			item.finish()
		}
	}
	first, err := life.runWork(true)
	if err != nil {
		t.Fatal(err)
	}
	defer finish(first)
	_, done := cache.demand(key)
	select {
	case <-started:
		t.Fatal("calibration started during playback")
	case <-time.After(25 * time.Millisecond):
	}
	finish(first)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("calibration failed to start once playback was idle")
	}

	next := make(chan []*encoderWork, 1)
	go func(result chan<- []*encoderWork) {
		work, _ := life.runWork(true)
		result <- work
	}(next)
	defer func() {
		allowDrain()
		if next != nil {
			finish(<-next)
		}
	}()
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("new playback encode did not cancel calibration")
	}
	select {
	case work := <-next:
		next = nil
		finish(work)
		t.Fatal("playback encoder could start before calibration exited")
	default:
	}
	allowDrain()
	second := <-next
	next = nil
	defer finish(second)
	select {
	case <-done:
		t.Fatal("preempted calibration completed as a measurement")
	default:
	}
	if result, measured := cache.measured(key); measured {
		t.Fatalf("preempted calibration cached %+v", result)
	}
	finish(second)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("preempted calibration did not retry when playback ended")
	}
}

func TestFixedVAAPIToneMapHonorsAutoCapacity(t *testing.T) {
	// Scope 4K Dolby Vision profile 8 (HDR10 base layer), matching Dune on Google TV.
	info := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
		{
			Type: "video", Codec: "hevc", Width: 3840, Height: 1600,
			DolbyVision: true, DolbyVisionProfile: 8,
			ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc",
		},
	}}
	caps := core.ClientCaps{
		VideoCodecs:   []string{"hevc", "h264"},
		HLSContainers: []string{"fmp4"},
		ExplicitNoHDR: true,
	}
	for _, accel := range []string{AccelVAAPI, AccelQSV} {
		t.Run(accel, func(t *testing.T) {
			hevcEnc := "hevc_" + accel
			h264Enc := "h264_" + accel
			m := &Manager{}
			st := &hardwareState{
				hw: core.HWAccel{Name: accel, Device: "/dev/dri/renderD128", Encoders: []string{hevcEnc, h264Enc}},
				feat: features{
					encoders: map[string]bool{hevcEnc: true, h264Enc: true},
					filters:  map[string]bool{"tonemapx": true, "scale_vaapi": true},
				},
			}
			st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
			m.state.Store(st)
			t.Cleanup(st.vaapiSpeed.close)

			auto := m.Decide(info, caps, core.DecideOptions{AudioStream: -1, SubtitleStream: -1})
			outW, outH := displayOutputSize(info.Video(), auto.MaxHeight)
			if !auto.ToneMap || auto.ReasonCode != "encoder_tonemap_calibration_pending" || vaapiResolutionClass(outW, outH) != 720 {
				t.Fatalf("unexpected Auto decision on %s: %+v", accel, auto)
			}
			variants, _ := VelaQualityVariants(info, auto, caps, 0, 0, 0, QualitySupport{HEVC: true, ToneMap: true})
			has4K, has1080p, has720p := false, false, false
			for _, fixed := range variants {
				err := m.AdmitDecision(info, fixed.Decision)
				switch fixed.StepHeight {
				case 2160:
					has4K = true
					if fixed.Rung.ID != "2160p24000k-hevc-sdr" {
						t.Fatalf("unexpected 4K SDR tone-map rung ID %q", fixed.Rung.ID)
					}
					var graph *GraphError
					if !errors.As(err, &graph) || graph.Code != ReasonEncoderToneMapCapacity {
						t.Fatalf("%s fixed 4K admission = %v, want tone-map capacity refusal", accel, err)
					}
				case 1080:
					has1080p = true
					var graph *GraphError
					if !errors.As(err, &graph) || graph.Code != ReasonEncoderToneMapCapacity {
						t.Fatalf("%s fixed 1080p admission = %v, want tone-map capacity refusal", accel, err)
					}
				case 720:
					has720p = true
					if err != nil {
						t.Fatalf("%s fixed 720p admission = %v", accel, err)
					}
				}
			}
			if !has4K || !has1080p || !has720p {
				t.Fatalf("%s missing fixed test variants: 4K=%v 1080p=%v 720p=%v (%+v)", accel, has4K, has1080p, has720p, variants)
			}

			// Once 1080p calibrates fast enough while 2160p remains unproven/slow,
			// 1080p fixed options become admissible while 2160p stays withheld.
			done := make(chan struct{})
			close(done)
			st.vaapiSpeed.runs[vaapiSpeedKey{
				vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: hevcEnc},
				input:        2160, output: 1080,
			}] = &vaapiSpeedEntry{done: done, result: vaapiSpeedResult{cpu: 1.8}}
			st.vaapiSpeed.runs[vaapiSpeedKey{
				vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: hevcEnc},
				input:        2160, output: 2160,
			}] = &vaapiSpeedEntry{done: done, result: vaapiSpeedResult{cpu: 0.72, gpu: 0.85}}

			for _, fixed := range variants {
				err := m.AdmitDecision(info, fixed.Decision)
				switch fixed.StepHeight {
				case 2160:
					var graph *GraphError
					if !errors.As(err, &graph) || graph.Code != ReasonEncoderToneMapCapacity {
						t.Fatalf("%s calibrated slow 4K admission = %v, want tone-map capacity refusal", accel, err)
					}
				case 1080, 720:
					if err != nil {
						t.Fatalf("%s calibrated %dp admission = %v, want nil", accel, fixed.StepHeight, err)
					}
				}
			}
		})
	}
}

func TestSessionCanSwapToVideoCopy(t *testing.T) {
	sdr := core.MediaInfo{
		Container: "mkv",
		Streams: []core.StreamInfo{
			{Type: "video", Codec: "hevc", Width: 3840, Height: 1600, BitDepth: 10},
		},
	}

	// Fixed encoded fMP4 HLS session (no Matroska copy contract, VideoCopy == false)
	// cannot transition to a video copy via SwapInput.
	fixedEncoded := &Session{
		container: ContainerFMP4,
		info:      sdr,
		decision:  core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, VideoCodec: "hevc", MaxHeight: 1600},
	}
	if fixedEncoded.CanSwapToVideoCopy() || fixedEncoded.SwapWouldCopyVideo(sdr) {
		t.Fatal("encoded fMP4 session reported it could swap to video copy")
	}

	// An adaptive session currently producing a non-primary encoded rung (wantTrack != 0)
	// stays on that encoded rung across SwapInput and cannot swap to a video copy.
	copyContract, ok := contractOf(sdr, core.Decision{Kind: core.DecisionRemux, VideoCopy: true})
	if !ok {
		t.Fatal("expected copy contract")
	}
	fixedRung := &Session{
		container: ContainerMatroska,
		info:      sdr,
		decision:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true},
		contract:  copyContract,
		wantTrack: 1,
	}
	if fixedRung.CanSwapToVideoCopy() || fixedRung.SwapWouldCopyVideo(sdr) {
		t.Fatal("non-zero wantTrack reported it could swap to video copy")
	}

	// Once copyFallback is latched, the session always encodes.
	fallbackSess := &Session{
		container:    ContainerMatroska,
		info:         sdr,
		decision:     core.Decision{Kind: core.DecisionRemux, VideoCopy: true},
		contract:     copyContract,
		copyFallback: true,
	}
	if fallbackSess.CanSwapToVideoCopy() || fallbackSess.SwapWouldCopyVideo(sdr) {
		t.Fatal("copyFallback session reported it could swap to video copy")
	}

	// A Matroska session with a copied contract on track 0 currently encoding
	// an incompatible fallback source can still swap back to a matching video copy.
	recoverable := &Session{
		container: ContainerMatroska,
		info:      sdr,
		decision:  core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, VideoCodec: "hevc"},
		contract:  copyContract,
	}
	if !recoverable.CanSwapToVideoCopy() || !recoverable.SwapWouldCopyVideo(sdr) {
		t.Fatal("Matroska session with copied contract could not recover to matching SDR copy")
	}
}
