package transcode

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func uhdCapacityFixture(t *testing.T, occupied int) (*Manager, *hardwareCapacity, core.HLSRequest) {
	t.Helper()
	fr := newFakeRunner()
	fr.segGate = make(chan struct{})
	m := newTestManager(t, fr, fastStartConfig(), WithoutHWDetection())
	m.editTestState(func(st *hardwareState) {
		st.hw = core.HWAccel{Name: AccelQSV, Encoders: []string{"hevc_qsv"}}
		st.feat.encoders = map[string]bool{"libx265": true}
	})
	gate := &hardwareCapacity{}
	runner := m.runner.(hardwareRunner)
	runner.gate = gate
	m.runner = runner
	broadcast, err := gate.acquire(t.Context(), Command{
		Args: []string{"-c:v", "h264_qsv"}, hardwareTry: true,
		hardwareLoad: hardwareLoad{width: 1920, height: occupied * 540},
	}, m.log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(broadcast.release)
	return m, gate, core.HLSRequest{
		InputURL: "fixture-input", LazyStart: true, Continuous: true,
		Info: core.MediaInfo{Duration: time.Minute, Streams: []core.StreamInfo{
			{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, PixelFormat: "yuv420p10le", ColorTransfer: "smpte2084"},
		}},
		Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", Container: ContainerFMP4, MaxHeight: 2160, BitrateKbps: 25000, AudioStream: -1, SubtitleStream: -1},
	}
}

func TestUHDOpeningReservesContinuationAlongsideBroadcast(t *testing.T) {
	for _, tc := range []struct {
		name, container string
		adaptive        bool
	}{
		{"Vela", ContainerFMP4, true},
		{"Jellyfin and Emby", ContainerMPEGTS, false},
		{"Plex", ContainerMatroska, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, gate, req := uhdCapacityFixture(t, 2)
			req.AdaptiveHLS, req.Decision.Container = tc.adaptive, tc.container
			session, err := m.StartHLS(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			s := session.(*Session)
			defer s.Close()
			used := func() int {
				gate.mu.Lock()
				defer gate.mu.Unlock()
				return gate.devices["qsv:default"].used
			}
			if got := used(); got != 6 {
				t.Fatalf("before any media request, reserved %d units including the broadcast, want 6", got)
			}
			if d := s.Decision(); d.MaxHeight != 1080 || d.VideoCodec != "hevc" || d.ToneMap {
				t.Fatalf("expected a 1080p HDR continuation, got %+v", d)
			}
			for _, seg := range []int{0, 5} {
				s.mu.Lock()
				err := s.startRunForLocked(seg, false, "opening or continuation request")
				var accel string
				if s.cur != nil {
					accel = s.cur.spec.Accel.Name
				}
				s.mu.Unlock()
				if err != nil || accel != AccelQSV || used() != 6 {
					t.Fatalf("segment %d: encoder %q, used %d, error %v", seg, accel, used(), err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if got := used(); got != 2 {
				t.Fatalf("after stop, reserved %d units, want the broadcast's 2", got)
			}
		})
	}
}

func TestUHDOpeningRefusesWithoutViableContinuation(t *testing.T) {
	m, _, req := uhdCapacityFixture(t, integratedEncodeBudget)
	if session, err := m.StartHLS(t.Context(), req); err == nil || session != nil {
		t.Fatalf("admission should refuse before exposing a session, got %v, %v", session, err)
	}
	if got := m.runner.(hardwareRunner).Runner.(*fakeRunner).startCount(); got != 0 {
		t.Fatalf("started %d encoders without capacity", got)
	}
}

func TestSoftwareEncodeCapacityUsesOutputSizeAndMeasuredSpeed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		height int
		speed  float64
		fits   bool
	}{
		{"unmeasured UHD", 2160, 0, false},
		{"realtime UHD", 2160, 1.2, true},
		{"unmeasured 1440p", 1440, 0, false},
		{"unmeasured HD", 1080, 0, true},
		{"slow HD", 1080, 0.8, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := runSpec{
				Info: core.MediaInfo{Streams: []core.StreamInfo{
					{Type: "video", Codec: "hevc", Width: 3840, Height: 2160},
				}},
				Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: tc.height},
			}
			if got := softwareEncodeFits(spec, tc.speed); got != tc.fits {
				t.Fatalf("software encode fit = %v, want %v", got, tc.fits)
			}
		})
	}
}
