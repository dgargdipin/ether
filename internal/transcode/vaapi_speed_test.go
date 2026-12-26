package transcode

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestVAAPIToneAdmission(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		cpu, gpu             float64
		busy                 bool
		activeCPU, activeGPU int
		route                string
	}{
		{"cold", 0, 0, false, 0, 0, "cpu"},
		{"faster CPU", 5.8, 1.38, false, 0, 0, "cpu"},
		{"busy CPU with GPU headroom", 3, 1.6, true, 0, 0, "gpu"},
		{"busy CPU with real-time GPU", 3, 1.05, true, 0, 0, "gpu"},
		{"HD 530 at 1080p stays on CPU", 40.91 / 30, 27.34 / 30, false, 0, 0, "cpu"},
		{"HD 530 GPU misses real time under CPU saturation", 40.91 / 30, 27.34 / 30, true, 0, 0, "cpu"},
		{"slower GPU stays off even if the contention estimate favors it", 1.9, 1.8, false, 0, 1, "cpu"},
		{"measured GPU meets admission floor when contention pushes CPU below it", 1.83, 1.8, false, 0, 1, "gpu"},
		{"failed GPU measurement cannot rescue CPU below admission floor", 1.83, 0, false, 0, 1, "unavailable"},
		{"faster GPU", 1.3, 1.4, false, 0, 0, "gpu"},
		{"GPU contention prefers CPU with spare CPU throughput", 3, 1.79, false, 0, 1, "cpu"},
		{"second 4K conversion fits on GPU", 1.46, 1.81, false, 0, 1, "gpu"},
		{"third 4K conversion exhausts shared bandwidth", 1.46, 1.81, false, 0, 2, "unavailable"},
		{"third CPU tone map can offload despite low host-wide CPU load", 4.07, 3.48, false, 2, 0, "gpu"},
		{"GPU contention pushes offload below real time", 1.1, 1.5, true, 0, 2, "unavailable"},
		{"only GPU meets floor", 1.1, 1.3, false, 0, 0, "gpu"},
		{"neither meets admission floor at idle", 1.1, 1.15, false, 0, 0, "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := vaapiSpeedResult{cpu: tc.cpu, gpu: tc.gpu, method: vaapiToneVulkanVPP}
			got := result.choose(720, tc.busy, tc.activeCPU, tc.activeGPU)
			if got.Route != tc.route || (got.method != "") != (tc.route == "gpu") {
				t.Fatalf("got %+v, want %s", got, tc.route)
			}
		})
	}
}

func TestManagerDecideStepsDownSlowVAAPIToneMap(t *testing.T) {
	newMgr := func(entries map[vaapiSpeedKey]vaapiSpeedResult, vulkanUnavailable bool) *Manager {
		m := &Manager{}
		st := &hardwareState{
			hw: core.HWAccel{
				Name:     AccelVAAPI,
				Device:   "/dev/dri/renderD128",
				Encoders: []string{"h264_vaapi", "hevc_vaapi"},
			},
			feat: features{
				encoders: map[string]bool{"h264_vaapi": true, "hevc_vaapi": true},
				filters:  map[string]bool{"tonemapx": true, "scale_vaapi": true},
			},
		}
		if vulkanUnavailable {
			st.feat.vaapiVulkan = &vaapiVulkanState{}
			st.feat.vaapiVulkan.lost.Store(true)
		}
		st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
		m.state.Store(st)
		t.Cleanup(st.vaapiSpeed.close)
		for k, res := range entries {
			done := make(chan struct{})
			close(done)
			st.vaapiSpeed.runs[k] = &vaapiSpeedEntry{done: done, result: res}
		}
		return m
	}

	hdrInfo := func(w, h int) core.MediaInfo {
		return core.MediaInfo{
			Container: "mpegts",
			Streams: []core.StreamInfo{
				{
					Index: 0, Type: "video", Codec: "hevc", Width: w, Height: h,
					ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc",
				},
				{Index: 1, Type: "audio", Codec: "pcm_bluray", Channels: 2},
			},
		}
	}
	sdrCaps := core.ClientCaps{
		Containers:    []string{"mp4"},
		HLSContainers: []string{"fmp4"},
		VideoCodecs:   []string{"h264"},
		AudioCodecs:   []string{"aac"},
	}
	opts := core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}

	key2160 := vaapiSpeedKey{
		vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"},
		input:        2160,
		output:       2160,
	}
	key1080 := vaapiSpeedKey{
		vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"},
		input:        2160,
		output:       1080,
	}

	t.Run("cold cache steps 4K down through unproven 1080p", func(t *testing.T) {
		m := newMgr(nil, false)
		d := m.Decide(hdrInfo(3840, 2160), sdrCaps, opts)
		if !d.ToneMap || d.MaxHeight != 720 {
			t.Fatalf("got ToneMap=%v MaxHeight=%d, want true 720", d.ToneMap, d.MaxHeight)
		}
	})

	t.Run("cold HEVC route keeps the negotiated codec at a lower resolution", func(t *testing.T) {
		m := newMgr(nil, false)
		caps := sdrCaps
		caps.VideoCodecs = []string{"h264", "hevc"}
		d := m.Decide(hdrInfo(3840, 2160), caps, opts)
		if !d.ToneMap || d.MaxHeight != 720 || d.VideoCodec != "hevc" {
			t.Fatalf("want 720p HEVC SDR, got %+v", d)
		}
	})

	t.Run("slow 4K steps down to 1080p", func(t *testing.T) {
		m := newMgr(map[vaapiSpeedKey]vaapiSpeedResult{
			key2160: {method: vaapiToneOpenCL, cpu: 0.69, gpu: 0.59},
			key1080: {method: vaapiToneOpenCL, cpu: 1.06, gpu: 1.34},
		}, false)
		d := m.Decide(hdrInfo(3840, 2160), sdrCaps, opts)
		if !d.ToneMap || d.MaxHeight != 1080 {
			t.Fatalf("got ToneMap=%v MaxHeight=%d, want true 1080", d.ToneMap, d.MaxHeight)
		}
	})

	t.Run("slow 4K scope movie fits 1920x1080 class", func(t *testing.T) {
		m := newMgr(map[vaapiSpeedKey]vaapiSpeedResult{
			key2160: {method: vaapiToneOpenCL, cpu: 0.69, gpu: 0.59},
			key1080: {method: vaapiToneOpenCL, cpu: 1.06, gpu: 1.34},
		}, false)
		info := hdrInfo(3840, 1600)
		d := m.Decide(info, sdrCaps, opts)
		w, h := displayOutputSize(info.Video(), d.MaxHeight)
		if !d.ToneMap || d.MaxHeight != 800 || vaapiResolutionClass(w, h) != 1080 {
			t.Fatalf("got ToneMap=%v MaxHeight=%d (%dx%d class=%d), want 800 (1920x800 class=1080)",
				d.ToneMap, d.MaxHeight, w, h, vaapiResolutionClass(w, h))
		}
	})

	t.Run("slow 4K and 1080p steps down to 720p", func(t *testing.T) {
		m := newMgr(map[vaapiSpeedKey]vaapiSpeedResult{
			key2160: {method: vaapiToneOpenCL, cpu: 0.69, gpu: 0.59},
			key1080: {method: vaapiToneOpenCL, cpu: 0.90, gpu: 0.95},
		}, false)
		d := m.Decide(hdrInfo(3840, 2160), sdrCaps, opts)
		if !d.ToneMap || d.MaxHeight != 720 {
			t.Fatalf("got ToneMap=%v MaxHeight=%d, want true 720", d.ToneMap, d.MaxHeight)
		}
	})

	t.Run("slow 720p steps down to a real-time 480p route", func(t *testing.T) {
		key := vaapiSpeedKey{
			vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"},
			input:        2160, output: 720,
		}
		slow := vaapiSpeedResult{method: vaapiToneVulkanVPP, cpu: 1.182, gpu: 1.153}
		key480 := key
		key480.output = 480
		m := newMgr(map[vaapiSpeedKey]vaapiSpeedResult{key: slow, key480: slow}, false)
		info := hdrInfo(3840, 2160)
		d := m.Decide(info, sdrCaps, core.DecideOptions{Protocol: core.ProtocolHLS})
		if !d.ToneMap || d.MaxHeight != 480 {
			t.Fatalf("got ToneMap=%v MaxHeight=%d, want true 480", d.ToneMap, d.MaxHeight)
		}
		if err := m.AdmitDecision(info, d); err != nil {
			t.Fatalf("working 480p route refused: %v", err)
		}
	})

	t.Run("capable 4K host stays at 2160p", func(t *testing.T) {
		m := newMgr(map[vaapiSpeedKey]vaapiSpeedResult{
			key2160: {method: vaapiToneOpenCL, cpu: 1.46, gpu: 1.81},
		}, false)
		d := m.Decide(hdrInfo(3840, 2160), sdrCaps, opts)
		if !d.ToneMap || d.MaxHeight != 2160 {
			t.Fatalf("got ToneMap=%v MaxHeight=%d, want true 2160", d.ToneMap, d.MaxHeight)
		}
	})

	t.Run("HDR-capable client keeps 4K HDR without stepping down", func(t *testing.T) {
		m := newMgr(map[vaapiSpeedKey]vaapiSpeedResult{
			key2160: {method: vaapiToneOpenCL, cpu: 0.69, gpu: 0.59},
		}, false)
		hdrCaps := core.ClientCaps{
			Containers:    []string{"mp4"},
			HLSContainers: []string{"fmp4"},
			VideoCodecs:   []string{"h264", "hevc"},
			AudioCodecs:   []string{"aac"},
			HDR10:         true,
		}
		d := m.Decide(hdrInfo(3840, 2160), hdrCaps, opts)
		if d.ToneMap {
			t.Fatalf("HDR client unexpectedly tone-mapped: %+v", d)
		}
		if d.Kind == core.DecisionTranscode && d.MaxHeight != 2160 {
			t.Fatalf("HDR client stepped down to %d, want 2160", d.MaxHeight)
		}
	})

	t.Run("disabled Vulkan measurement still requires a proven CPU route", func(t *testing.T) {
		m := newMgr(map[vaapiSpeedKey]vaapiSpeedResult{
			key2160: {method: vaapiToneVulkanVPP, cpu: 0.69, gpu: 1.8},
			key1080: {method: vaapiToneVulkanVPP, cpu: 1.5, gpu: 1.8},
		}, true)
		d := m.Decide(hdrInfo(3840, 2160), sdrCaps, opts)
		if !d.ToneMap || d.MaxHeight != 1080 {
			t.Fatalf("got ToneMap=%v MaxHeight=%d, want true 1080", d.ToneMap, d.MaxHeight)
		}
	})

	t.Run("measured 1080p CPU route wins over a slow lower rung", func(t *testing.T) {
		key720 := key1080
		key720.output = 720
		m := newMgr(map[vaapiSpeedKey]vaapiSpeedResult{
			key720:  {cpu: 1.12},
			key1080: {method: vaapiToneVulkanVPP, cpu: 1.30, gpu: 1.49, cpuScale: true},
		}, true)
		info := hdrInfo(3840, 2160)
		d := m.Decide(info, sdrCaps, opts)
		if d.MaxHeight != 1080 {
			t.Fatalf("measured 1080p route masked by lower rung: %+v", d)
		}
		if err := m.AdmitDecision(info, d); err != nil {
			t.Fatalf("measured 1080p CPU route refused: %v", err)
		}
		spec := runSpec{Info: info, Decision: d, Accel: m.hardware().hw}
		release := m.admitVAAPITone(&spec, "live")
		if release != nil {
			defer release(nil)
		}
		if got := spec.vaapiToneDecision; got == nil || got.Route != "cpu" || !got.cpuScale || got.GPU != 0 {
			t.Fatalf("wanted measured hardware scale and CPU tone map, got %+v", got)
		}
	})
}

func TestManagerAdmitDecisionVAAPIToneMap(t *testing.T) {
	newMgr := func(entries map[vaapiSpeedKey]vaapiSpeedResult) *Manager {
		m := &Manager{
			sessions: make(map[string]*Session),
			tempDir:  t.TempDir(),
			runner:   newFakeRunner(),
			log:      slog.New(slog.DiscardHandler),
		}
		st := &hardwareState{
			ffmpeg: "ffmpeg",
			hw: core.HWAccel{
				Name:     AccelVAAPI,
				Device:   "/dev/dri/renderD128",
				Encoders: []string{"h264_vaapi", "hevc_vaapi"},
			},
			feat: features{
				encoders: map[string]bool{"h264_vaapi": true, "hevc_vaapi": true},
				filters:  map[string]bool{"tonemapx": true, "scale_vaapi": true},
			},
		}
		st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
		m.state.Store(st)
		t.Cleanup(st.vaapiSpeed.close)
		for k, res := range entries {
			done := make(chan struct{})
			close(done)
			st.vaapiSpeed.runs[k] = &vaapiSpeedEntry{done: done, result: res}
		}
		return m
	}

	info := core.MediaInfo{
		Container: "mpegts",
		Duration:  time.Hour,
		Streams: []core.StreamInfo{
			{
				Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160,
				ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc",
			},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2},
		},
	}
	key720 := vaapiSpeedKey{
		vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"},
		input:        2160,
		output:       720,
	}
	toneDec := func(maxH int) core.Decision {
		return core.Decision{
			Kind:       core.DecisionTranscode,
			Container:  ContainerFMP4,
			VideoCodec: "h264",
			MaxHeight:  maxH,
			ToneMap:    true,
			AudioCodec: "aac",
		}
	}

	t.Run("slow 720p rejects 720p, 1080p, and 2160p tone-map with GraphError while admitting copy", func(t *testing.T) {
		m := newMgr(map[vaapiSpeedKey]vaapiSpeedResult{
			key720: {method: vaapiToneOpenCL, cpu: 1.13, gpu: 1.03},
		})
		for _, h := range []int{720, 1080, 2160} {
			err := m.AdmitDecision(info, toneDec(h))
			var ge *GraphError
			if !errors.As(err, &ge) {
				t.Fatalf("AdmitDecision(%dp) = %v, want *GraphError", h, err)
			}
		}
		copyDec := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: ContainerFMP4}
		if err := m.AdmitDecision(info, copyDec); err != nil {
			t.Fatalf("AdmitDecision(copy) = %v, want nil", err)
		}
		// StartHLS with LazyStart=true must also reject synchronously before returning 200 OK.
		if _, err := m.StartHLS(context.Background(), core.HLSRequest{
			SessionID: "lazy-unadmitted",
			InputURL:  "http://127.0.0.1/test.m2ts",
			Info:      info,
			Decision:  toneDec(720),
			LazyStart: true,
		}); !errors.As(err, new(*GraphError)) {
			t.Fatalf("StartHLS(LazyStart=true) = %v, want *GraphError", err)
		}
	})

	t.Run("cold or fast 720p is admitted", func(t *testing.T) {
		cold := newMgr(nil)
		if err := cold.AdmitDecision(info, toneDec(720)); err != nil {
			t.Fatalf("cold AdmitDecision = %v, want nil", err)
		}
		fast := newMgr(map[vaapiSpeedKey]vaapiSpeedResult{
			key720: {method: vaapiToneOpenCL, cpu: 2.1, gpu: 1.8},
		})
		if err := fast.AdmitDecision(info, toneDec(720)); err != nil {
			t.Fatalf("fast AdmitDecision = %v, want nil", err)
		}
	})

	t.Run("contended VAAPI tone-map returns ErrStreamLimit", func(t *testing.T) {
		m := newMgr(map[vaapiSpeedKey]vaapiSpeedResult{
			key720: {method: vaapiToneOpenCL, cpu: 1.46, gpu: 1.81},
		})
		device := vaapiDevice(m.HWAccel())
		vaapiToneAdmission.Lock()
		prevCPU := vaapiToneAdmission.cpu
		if vaapiToneAdmission.gpu == nil {
			vaapiToneAdmission.gpu = make(map[string]int)
		}
		prevGPU := vaapiToneAdmission.gpu[device]
		vaapiToneAdmission.gpu[device] = 2
		vaapiToneAdmission.Unlock()
		t.Cleanup(func() {
			vaapiToneAdmission.Lock()
			vaapiToneAdmission.cpu = prevCPU
			if prevGPU == 0 {
				delete(vaapiToneAdmission.gpu, device)
			} else {
				vaapiToneAdmission.gpu[device] = prevGPU
			}
			vaapiToneAdmission.Unlock()
		})

		if err := m.AdmitDecision(info, toneDec(720)); !errors.Is(err, core.ErrStreamLimit) {
			t.Fatalf("contended AdmitDecision = %v, want core.ErrStreamLimit", err)
		}
	})

	t.Run("replacement preflight discounts only its own retiring encoder", func(t *testing.T) {
		m := newMgr(map[vaapiSpeedKey]vaapiSpeedResult{
			key720: {method: vaapiToneOpenCL, cpu: 1.05, gpu: 1.45},
		})
		st := m.hardware()
		spec := runSpec{Info: info, Decision: toneDec(720), Accel: st.hw, Features: st.feat}
		release := m.admitVAAPITone(&spec, "outgoing")
		if release == nil {
			t.Fatal("could not admit the outgoing encoder on an idle host")
		}
		defer release(nil)
		if err := m.AdmitDecision(info, toneDec(720)); !errors.Is(err, ErrVAAPIToneCapacity) {
			t.Fatalf("unrelated admission = %v, want tone-map capacity refusal", err)
		}
		if err := m.AdmitReplacementDecision(info, toneDec(720), "other-session"); !errors.Is(err, ErrVAAPIToneCapacity) {
			t.Fatalf("different session replacement = %v, want tone-map capacity refusal", err)
		}
		if err := m.AdmitReplacementDecision(info, toneDec(720), "outgoing"); err != nil {
			t.Fatalf("same session replacement = %v", err)
		}
		// The old run still holds admission when the replacement reaches
		// launch. Both leases must share a single tone-map slot.
		next := runSpec{Info: info, Decision: toneDec(720), Accel: st.hw, Features: st.feat}
		finishNext := m.admitVAAPITone(&next, "outgoing")
		if finishNext == nil {
			t.Fatalf("replacement launch rejected despite preflight: %+v", next.vaapiToneDecision)
		}
		defer finishNext(nil)
		if next.vaapiToneDecision.Route != "gpu" {
			t.Fatalf("replacement launch selected %q, want GPU", next.vaapiToneDecision.Route)
		}
		vaapiToneAdmission.Lock()
		total := vaapiToneAdmission.gpu[vaapiDevice(st.hw)]
		vaapiToneAdmission.Unlock()
		if total != 1 {
			t.Fatalf("overlapping leases charged %d GPU slots, want one", total)
		}
	})
}

func TestStereoVideoAdmission(t *testing.T) {
	m := &Manager{}
	for _, layout := range []string{"HSBS", "HOU", "MVC", "MV-HEVC"} {
		info := core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Stereo3D: layout}}}
		encode := core.Decision{Kind: core.DecisionTranscode}
		if err := m.AdmitDecision(info, encode); !errors.Is(err, core.ErrStereoVideoEncode) {
			t.Errorf("%s video encode admission = %v", layout, err)
		}
		audioOnly := core.Decision{Kind: core.DecisionTranscode, VideoCopy: true}
		if err := m.AdmitDecision(info, audioOnly); err != nil {
			t.Errorf("%s video copy with audio conversion = %v", layout, err)
		}
	}
}
