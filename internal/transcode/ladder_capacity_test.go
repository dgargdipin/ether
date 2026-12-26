package transcode

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

func TestAdaptiveLadderCapacityUsesGuardedDecodeSpeed(t *testing.T) {
	m := &Manager{encodeSpeeds: lru.New(lru.Options[encodeSpeedKey, encodeSpeedSample]{MaxEntries: 8})}
	st := &hardwareState{
		hw:   core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD128", Encoders: []string{"h264_vaapi"}},
		feat: features{filters: map[string]bool{"tonemapx": true}},
	}
	info := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
		{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, PixelFormat: "yuv420p10le",
			ColorTransfer: "smpte2084", FrameRate: 24},
	}}
	req := core.HLSRequest{Info: info, ReleaseID: "guarded", AdaptiveHLS: true}
	m.softwareDecodeReleases.Store(req.ReleaseID, struct{}{})
	capacity := ladderCapacity{manager: m, hardware: st, request: req, protocol: core.ProtocolHLS}
	decision := core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4,
		VideoCodec: "h264", ToneMap: true, MaxHeight: 2160, BitrateKbps: 24000}
	spec := runSpec{Info: info, Decision: decision, Protocol: core.ProtocolHLS, AdaptiveHLS: true,
		Accel: st.hw, Features: st.feat, SoftwareDecode: true}
	cpuCommand := continuationCommand(spec)
	hardwareDecodeCommand := cpuCommand
	hardwareDecodeCommand.Args = append(append([]string(nil), cpuCommand.Args...), "-hwaccel", "vaapi")
	m.encodeSpeeds.Add(m.encodeSpeedKey(spec, hardwareDecodeCommand, nil), encodeSpeedSample{at: time.Now(), speed: 3.0})
	if capped, reason := capacity.capBase(decision); capped.MaxHeight != 1080 || reason == "" {
		t.Fatalf("guarded route with only a hardware-decode sample = %dp, %q", capped.MaxHeight, reason)
	}

	for _, speed := range []float64{1.25, 1.3} {
		m.encodeSpeeds.Add(m.encodeSpeedKey(spec, cpuCommand, nil), encodeSpeedSample{at: time.Now(), speed: speed})
		want := 1080
		if speed >= ladderRealtimeMargin {
			want = 2160
		}
		if capped, reason := capacity.capBase(decision); capped.MaxHeight != want {
			t.Errorf("guarded route at %.2fx = %dp, want %dp (%s)", speed, capped.MaxHeight, want, reason)
		}
	}

	copyDecision := decision
	copyDecision.VideoCopy = true
	if got, reason := capacity.capBase(copyDecision); got.MaxHeight != 2160 || reason != "" {
		t.Fatalf("copy was capped at %dp (%s)", got.MaxHeight, reason)
	}
}
