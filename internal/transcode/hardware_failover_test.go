package transcode

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestSelectRunHardwareFailover(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failed   bool
		full     bool
		hdr      bool
		thirdGPU bool
		want     string
	}{
		{name: "device failure", failed: true, want: AccelNVENC},
		{name: "device full", full: true, want: AccelNVENC},
		{name: "no capable device", failed: true, hdr: true, want: AccelNone},
		{name: "HDR skips device without tone mapping", failed: true, hdr: true, thirdGPU: true, want: AccelVideoToolbox},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decode := fakeDecodeCapabilities{allow: func(core.HWAccel, *core.StreamInfo) bool { return true }}
			first := &hardwareState{hw: core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}}, feat: features{decode: decode}}
			second := &hardwareState{hw: core.HWAccel{Name: AccelNVENC, Encoders: []string{"h264_nvenc"}}, feat: features{decode: decode}}
			first.alternatives = []*hardwareState{second}
			if tc.thirdGPU {
				first.alternatives = append(first.alternatives, &hardwareState{
					hw: core.HWAccel{Name: AccelVideoToolbox, Encoders: []string{"h264_videotoolbox"}},
					feat: features{
						decode:   decode,
						hwaccels: map[string]bool{"videotoolbox": true},
						filters:  map[string]bool{"scale_vt": true, "tonemap_videotoolbox": true},
					},
				})
			}
			gate := &hardwareCapacity{}
			if tc.full {
				res, err := gate.acquire(t.Context(), Command{Args: []string{"-c:v", "h264_qsv"}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer res.release()
			}
			m := &Manager{runner: hardwareRunner{gate: gate}}
			fallback := &hardwareFailover{}
			video := core.StreamInfo{Type: "video", Codec: "hevc", Width: 1920, Height: 1080}
			if tc.hdr {
				video.BitDepth, video.ColorTransfer = 10, "smpte2084"
			}
			spec := runSpec{
				Info:     core.MediaInfo{Streams: []core.StreamInfo{video}},
				Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", ToneMap: tc.hdr},
			}
			selectDevice := func() string {
				_, picked := m.selectRunHardware(first, spec, fallback.failed, "play", func(*runSpec, *hardwareState) {})
				return picked.Accel.Name
			}
			if !tc.hdr && !tc.full && selectDevice() != AccelQSV {
				t.Fatal("healthy preferred device was not selected")
			}
			if tc.failed {
				fallback.reject(first.hw, "device failed")
			}
			if got := selectDevice(); got != tc.want {
				t.Fatalf("selected %s, want %s", got, tc.want)
			}
		})
	}
}
