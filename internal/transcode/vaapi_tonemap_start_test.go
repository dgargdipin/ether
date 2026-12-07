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
			m := &Manager{
				hw: core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD128", Encoders: []string{"h264_vaapi"}},
				feat: features{
					encoders: map[string]bool{"h264_vaapi": true},
					filters:  map[string]bool{"tonemapx": true, "scale_vaapi": true},
				},
			}
			m.vaapiSpeed = newVAAPISpeedCache(m)
			t.Cleanup(m.vaapiSpeed.close)
			if tc.result != nil {
				done := make(chan struct{})
				close(done)
				m.vaapiSpeed.runs[key] = &vaapiSpeedEntry{done: done, result: *tc.result}
			}
			request := opts
			if tc.protocol != "" {
				request.Protocol = tc.protocol
			}
			d := m.Decide(info, caps, request)
			if !d.ToneMap || d.MaxHeight != tc.want {
				t.Fatalf("got tone-map=%v at %dp, want tone-map at %dp (%s)", d.ToneMap, d.MaxHeight, tc.want, d.Reason)
			}
			if tc.want == 720 && (d.ReasonCode != "encoder_tonemap_capacity" || !strings.Contains(d.Reason, "server encoder capacity")) {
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
	m := &Manager{
		tempDir: t.TempDir(),
		feat:    features{vaapiToneMap: func(vaapiToneKey) vaapiToneMethod { return "" }},
		log:     slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
		runner: sourceProbeTestRunner{run: func(context.Context, Command) error {
			calls++
			return errors.New("sample encoder failed")
		}},
	}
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

func TestVAAPICalibrationYieldsToPlaybackEncode(t *testing.T) {
	started := make(chan struct{}, 2)
	canceled := make(chan struct{}, 2)
	canDrain := make(chan struct{})
	allowDrain := sync.OnceFunc(func() { close(canDrain) })
	m := &Manager{
		tempDir: t.TempDir(),
		log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		feat:    features{vaapiToneMap: func(vaapiToneKey) vaapiToneMethod { return "" }},
		runner: sourceProbeTestRunner{run: func(ctx context.Context, _ Command) error {
			started <- struct{}{}
			<-ctx.Done()
			canceled <- struct{}{}
			<-canDrain
			return ctx.Err()
		}},
	}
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
	m := &Manager{
		hw: core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD128", Encoders: []string{"hevc_vaapi"}},
		feat: features{
			encoders: map[string]bool{"hevc_vaapi": true},
			filters:  map[string]bool{"tonemapx": true, "scale_vaapi": true},
		},
	}
	m.vaapiSpeed = newVAAPISpeedCache(m)
	t.Cleanup(m.vaapiSpeed.close)
	info := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
		{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, ColorTransfer: "smpte2084"},
	}}
	caps := core.ClientCaps{VideoCodecs: []string{"hevc"}, HLSContainers: []string{"fmp4"}}
	auto := m.Decide(info, caps, core.DecideOptions{AudioStream: -1, SubtitleStream: -1})
	variants, _ := VelaQualityVariants(info, auto, caps, 0, 0, 0, QualitySupport{HEVC: true, ToneMap: true})
	has4K, has720p := false, false
	for _, fixed := range variants {
		err := m.AdmitDecision(info, fixed.Decision)
		switch fixed.Rung.Height {
		case 2160:
			has4K = true
			var graph *GraphError
			if !errors.As(err, &graph) || graph.Code != ReasonEncoderToneMapCapacity {
				t.Fatalf("fixed 4K admission = %v, want tone-map capacity refusal", err)
			}
		case 720:
			has720p = true
			if err != nil {
				t.Fatalf("fixed 720p admission = %v", err)
			}
		}
	}
	if !has4K || !has720p || auto.MaxHeight != 720 {
		t.Fatalf("missing fixed test variants or unexpected Auto output: %+v, %+v", variants, auto)
	}
}
