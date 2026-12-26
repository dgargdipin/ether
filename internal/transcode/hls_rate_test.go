package transcode

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestHLSRateFitsAdvertisedPeak(t *testing.T) {
	for _, audio := range []int{0, 192, 1500} {
		for _, nominal := range []int{800, 8000} {
			for _, fps := range []float64{10, 60} {
				info := ladderInfo(1080, nominal)
				info.Streams[0].FrameRate = fps
				info.Streams[1].BitrateKbps = audio
				d := core.Decision{VideoCodec: "h264", BitrateKbps: nominal + audio, AudioCopy: true, AudioStream: 1}
				if audio == 0 {
					d.AudioStream = -1
				}
				peak := peakKbps(nominal + audio)
				for _, old := range []rateControl{{}, {Quality: true, MaxrateKbps: peak, BufsizeKbps: peak * 8}, {Quality: true, MaxrateKbps: 300, BufsizeKbps: 2400}} {
					rate := boundedHLSRate(info, d, old, peak, 2*time.Second)
					if got := encodedHLSPeakKbps(info, d, rate, 2*time.Second); got > peak {
						t.Fatalf("audio=%d nominal=%d fps=%v rate=%+v computed=%d advertised=%d", audio, nominal, fps, rate, got, peak)
					}
					if rate.TargetKbps > nominal || (old.MaxrateKbps > 0 && rate.MaxrateKbps > old.MaxrateKbps) {
						t.Fatalf("raised existing budget: %+v", rate)
					}
					if !keepsVBVFloor(rate, fps) {
						t.Fatalf("VBV below the floor: %+v fps=%v", rate, fps)
					}
				}
			}
		}
	}
}

func TestAdaptiveHLSRateAndBandwidth(t *testing.T) {
	info := ladderInfo(1080, 12000)
	d := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", BitrateKbps: 6000, AudioStream: -1}
	s := Session{
		info: info, adaptiveHLS: true, proto: core.ProtocolHLS,
		container: ContainerFMP4, segDur: 4 * time.Second,
		rungs: []rung{{id: "base", decision: d, peakKbps: 7200}},
	}
	for _, tc := range []struct {
		cap, target, maxrate, buffer int
	}{{0, 6000, 9000, 12000}, {7200, 5805, 5805, 1451}} {
		s.adaptiveMaxKbps = tc.cap
		rp := runPlan{decision: d}
		s.boundHLSRateLocked(0, 0, &rp)
		rate := rp.rate
		if rate.TargetKbps != tc.target || rate.MaxrateKbps != tc.maxrate || rate.BufsizeKbps != tc.buffer {
			t.Fatalf("cap=%d: unexpected rate %+v", tc.cap, rate)
		}
		if got, want := s.rungsLocked()[0].Bandwidth, encodedHLSPeakKbps(info, d, rate, 2*time.Second)*1000; got != want || tc.cap > 0 && got > tc.cap*1000 {
			t.Fatalf("cap=%d: advertised %d, encoder peak %d", tc.cap, got, want)
		}
	}
}

// keepsVBVFloor allows the one kbit lost to flooring the buffer.
func keepsVBVFloor(rate rateControl, fps float64) bool {
	return rate.BufsizeKbps+1 >= vbvFloorKbits(rate.MaxrateKbps, fps) && rate.BufsizeKbps*4+4 >= rate.MaxrateKbps
}

// #1741: a tight delivery peak lowers the target and maxrate. It never squeezes
// the VBV buffer to one frame, on any planner, at any common frame rate.
func TestTightHLSPeakKeepsVBVWindow(t *testing.T) {
	for _, fps := range []float64{23.976, 24, 25, 30, 60} {
		for _, window := range []time.Duration{500 * time.Millisecond, 2 * time.Second} {
			for _, tc := range []struct{ video, audio int }{{2400, 128}, {2400, 0}, {8000, 640}, {400, 128}} {
				info := ladderInfo(2160, 40000)
				info.Streams[0].FrameRate = fps
				d := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", MaxHeight: 720, AudioCodec: "aac",
					AudioBitrateKbps: tc.audio, AudioStream: 1, BitrateKbps: tc.video + tc.audio}
				if tc.audio == 0 {
					d.AudioCodec, d.AudioStream = "", -1
				}
				// A ladder rendition declares 1.2x its average: the tight case.
				peak := peakKbps(d.BitrateKbps)
				name := fmt.Sprintf("fps=%v window=%v video=%d audio=%d", fps, window, tc.video, tc.audio)
				for planner, rate := range map[string]rateControl{
					"adaptive":  adaptiveHLSRate(info, d, rateControl{}, peak, window),
					"bounded":   boundedHLSRate(info, d, rateControl{}, peak, window),
					"velaFloor": velaFloorRate(info, d, boundedHLSRate(info, d, rateControl{}, peak, window)),
				} {
					if rate.TargetKbps <= 0 || rate.TargetKbps > videoBitrate(info, d) || rate.MaxrateKbps < rate.TargetKbps {
						t.Fatalf("%s %s: rate %+v", planner, name, rate)
					}
					if !keepsVBVFloor(rate, fps) {
						t.Fatalf("%s %s: VBV below a quarter second of maxrate: %+v", planner, name, rate)
					}
					if got := encodedHLSPeakKbps(info, d, rate, window); got > peak {
						t.Fatalf("%s %s: rate %+v peaks at %d over the declared %d", planner, name, rate, got, peak)
					}
				}
			}
		}
	}
}

// The reported Vela rendition: 720p 2400k HEVC over the half-second opening
// cut. It used to get -maxrate 2402k -bufsize 100k (one frame at 24 fps).
func TestVelaOpeningRateKeepsKeyframeBuffer(t *testing.T) {
	info := ladderInfo(2160, 40000)
	info.Streams[0].FrameRate = 24
	d := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", MaxHeight: 720, AudioCodec: "aac",
		AudioBitrateKbps: 128, AudioStream: 1, BitrateKbps: 2528}
	rate := adaptiveHLSRate(info, d, rateControl{}, peakKbps(d.BitrateKbps), 500*time.Millisecond)
	if rate.BufsizeKbps < rate.MaxrateKbps/4 || rate.BufsizeKbps <= 100 || rate.MaxrateKbps >= 2400 {
		t.Fatalf("rate = %+v", rate)
	}
}

func TestQSVRateControlFailureKeepsGPUHealthy(t *testing.T) {
	stderr := "[hevc_qsv @ 0x5] Invalid FrameType:0.\n[vost#0:0/hevc_qsv] Error submitting video frame to the encoder\n" +
		"Error encoding a frame: Invalid data found when processing input\n"
	qsv := runSpec{Accel: core.HWAccel{Name: AccelQSV, Device: "/dev/dri/renderD128"}, Decision: core.Decision{VideoCodec: "hevc"}}
	if !looksLikeEncoderFailure(stderr, qsv) || !rateControlFailure(qsv, stderr) || !skipHardwareCooldown(qsv, stderr) {
		t.Fatal("QSV rate-control stop treated as a device fault")
	}
	m := &Manager{}
	var f hardwareFailover
	f.rejectEncoderFailure(m, qsv, nil, stderr, "hardware encoder failed")
	if !f.failed[routeFor(qsv.Accel)] || len(m.hwFailed) != 0 {
		t.Fatalf("session failover=%v manager health=%v", f.failed, m.hwFailed)
	}
	device := "[hevc_qsv @ 0x5] Error submitting video frame to the encoder\nError encoding a frame: Input/output error\n"
	if rateControlFailure(qsv, device) || skipHardwareCooldown(qsv, device) {
		t.Fatal("a device error skipped the cooldown")
	}
	f.rejectEncoderFailure(m, qsv, nil, device, "hardware encoder failed")
	if len(m.hwFailed) != 1 {
		t.Fatalf("device fault not recorded: %v", m.hwFailed)
	}
}

func TestAdaptiveHLSHardwareUsesBitrateControl(t *testing.T) {
	for _, tc := range []struct {
		accel, encoder, codec, bitrateMode, maxrate string
	}{
		{AccelVAAPI, "h264_vaapi", "h264", "VBR", "9000k"},
		{AccelVAAPI, "hevc_vaapi", "hevc", "CBR", "6000k"},
		{AccelQSV, "h264_qsv", "h264", "", "9000k"},
		{AccelQSV, "hevc_qsv", "hevc", "", "9000k"},
		{AccelNVENC, "h264_nvenc", "h264", "", "9000k"},
		{AccelNVENC, "hevc_nvenc", "hevc", "", "9000k"},
	} {
		t.Run(tc.encoder, func(t *testing.T) {
			hw := core.HWAccel{Name: tc.accel, Encoders: []string{tc.encoder},
				VAAPIQualityRC:  map[string]string{tc.encoder: "QVBR"},
				VAAPIBitrateRC:  map[string]string{tc.encoder: tc.bitrateMode},
				QSVBitrateModes: map[string][]string{tc.encoder: {qsvVBR, qsvICQ}},
			}
			s := runSpec{AdaptiveHLS: true, Accel: hw, QSVMode: qsvICQ,
				Rate: rateControl{Quality: true, TargetKbps: 6000, MaxrateKbps: 9000, BufsizeKbps: 12000}}
			args := planEncodeArgs(s, picturePlan{w: 1920, h: 1080}, tc.encoder, tc.codec, tc.accel == AccelVAAPI)
			mustContain(t, args, "-b:v 6000k", "-maxrate "+tc.maxrate, "-bufsize 12000k")
			mustNotContain(t, args, "-global_quality", "-look_ahead", "-cq")
			if tc.accel == AccelVAAPI {
				mustContain(t, args, "-rc_mode "+tc.bitrateMode)
			}
		})
	}
}

func TestAdaptiveHLSRejectsQualityOnlyHardware(t *testing.T) {
	for _, hw := range []core.HWAccel{
		{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"},
			VAAPIBitrateRC: map[string]string{"h264_vaapi": "CQP"}},
		{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"},
			VAAPIBitrateRC: map[string]string{"h264_vaapi": "QVBR"}},
		{Name: AccelQSV, Encoders: []string{"h264_qsv"},
			QSVBitrateModes: map[string][]string{"h264_qsv": {qsvICQ}}},
	} {
		spec := runSpec{AdaptiveHLS: true, Accel: hw, Decision: core.Decision{VideoCodec: "h264"}}
		if enc, hardware := spec.videoEncoder(); enc != "libx264" || hardware {
			t.Fatalf("%+v: got %s, want software fallback", hw, enc)
		}
	}
}

func TestHLSRateAppliedToRampSteadyAndRung(t *testing.T) {
	for _, vbv := range []bool{false, true} {
		t.Run(fmt.Sprint(vbv), func(t *testing.T) {
			fr := newFakeRunner()
			m := newTestManager(t, fr, config.Transcode{FastStart: true, ABRLadder: true, VBVReservoir: vbv})
			req := remuxRequest(t, "rate-contract", time.Minute)
			req.Info = ladderInfo(2160, 40000)
			req.Decision = core.Decision{Kind: core.DecisionTranscode, Container: ContainerMPEGTS, VideoCodec: "h264", BitrateKbps: 8000, MaxHeight: 1080, AudioCopy: true, AudioStream: 1}
			s := startSession(t, m, req)
			s.mu.Lock()
			defer s.mu.Unlock()
			if len(s.rungs) < 2 {
				t.Fatal("missing ladder")
			}
			for _, step := range []struct{ track, seg int }{{0, 0}, {0, 2}, {1, 2}} {
				s.wantTrack = step.track
				if err := s.startRunLocked(step.seg, false); err != nil {
					t.Fatal(err)
				}
				spec := s.cur.spec
				if got := encodedHLSPeakKbps(s.info, spec.Decision, spec.Rate, s.hlsPeakWindowLocked()); got > s.rungPeakKbpsLocked(step.track) {
					t.Fatalf("step=%+v spec=%+v peak=%d", step, spec.Rate, got)
				}
				if argValue(fr.lastStart(), "-bufsize") != fmt.Sprintf("%dk", spec.Rate.BufsizeKbps) {
					t.Fatal("rate not passed to encoder")
				}
			}
		})
	}
}

func TestSourceOutputBudgetSurvivesRunRestart(t *testing.T) {
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{})
	req := remuxRequest(t, "source-budget", time.Minute)
	req.Info = ladderInfo(1080, 12000)
	req.Decision = core.Decision{
		Kind: core.DecisionRemux, Container: ContainerFMP4,
		VideoCopy: true, AudioCopy: true, AudioStream: 1,
	}
	s := startSession(t, m, req)
	const budget = 2500
	d, err := s.ReduceOutputBitrate(t.Context(), req.InputURL, budget)
	if err != nil || d.Kind != core.DecisionTranscode || d.VideoCopy {
		t.Fatalf("output reduction: decision=%+v err=%v", d, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	check := func() {
		t.Helper()
		spec := s.cur.spec
		if spec.Input != req.InputURL || spec.Decision.VideoCopy || spec.Target == nil || spec.Target.width != req.Info.Video().Width {
			t.Fatalf("lost input or picture format: decision=%+v contract=%v", spec.Decision, spec.Target)
		}
		if peak := encodedHLSPeakKbps(s.info, spec.Decision, spec.Rate, s.hlsPeakWindowLocked()); peak > budget {
			t.Fatalf("encoded peak = %d kb/s, budget = %d kb/s", peak, budget)
		}
	}
	check()
	if err := s.startRunForLocked(4, false, "seek"); err != nil {
		t.Fatal(err)
	}
	check()
}

// #1741: only the half-second opening cuts are bounded over half a second.
// A run that starts in them ends with them when the steady window allows a
// different rate; later runs encode at the steady window's rate. Every
// segment stays within the rendition's declared peak.
func TestVelaOpeningWindowOnlyForOpeningRuns(t *testing.T) {
	for _, fps := range []float64{23.976, 24, 25, 30, 60} {
		info := ladderInfo(2160, 40000)
		info.Streams[0].FrameRate = fps
		d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "hevc", MaxHeight: 720,
			AudioCodec: "aac", AudioBitrateKbps: 128, AudioStream: 1, BitrateKbps: 2528}
		peak := peakKbps(d.BitrateKbps)
		plan := buildTimeline(time.Minute, 4*time.Second, timelineOptions{steadyMode: ModeTranscode,
			opening: []time.Duration{500 * time.Millisecond, 500 * time.Millisecond, time.Second}})
		s := Session{info: info, decision: d, adaptiveHLS: true, velaRungSwitch: true, velaOpening: &core.VelaOpeningPolicy{},
			proto: core.ProtocolHLS, container: ContainerFMP4, segDur: 4 * time.Second, plan: plan,
			rungs: []rung{{id: "720p2400k-hevc-hdr10", decision: d, peakKbps: peak}}}
		if s.velaOpeningEndLocked() != 3 || s.hlsPeakWindowLocked() != 500*time.Millisecond {
			t.Fatalf("opening end %d, session window %v", s.velaOpeningEndLocked(), s.hlsPeakWindowLocked())
		}
		var opening, steady rateControl
		for seg := range 6 {
			rp := runPlan{decision: d, planEnd: -1}
			s.fitRunRateLocked(0, seg, &rp)
			wantEnd := -1
			if seg < 3 {
				wantEnd, opening = 3, rp.rate
			} else {
				steady = rp.rate
			}
			if rp.planEnd != wantEnd || !keepsVBVFloor(rp.rate, fps) {
				t.Fatalf("fps=%v seg=%d: planEnd=%d rate=%+v", fps, seg, rp.planEnd, rp.rate)
			}
			last := plan.Total()
			if rp.planEnd > 0 {
				last = rp.planEnd
			}
			for n := seg; n < last; n++ {
				if got := encodedHLSPeakKbps(info, d, rp.rate, min(plan.Dur(n), 2*time.Second)); got > peak {
					t.Fatalf("fps=%v run@%d segment %d (%v): rate %+v peaks at %d over the declared %d", fps, seg, n, plan.Dur(n), rp.rate, got, peak)
				}
			}
		}
		if steady.TargetKbps <= opening.TargetKbps || steady.TargetKbps < 2300 {
			t.Fatalf("fps=%v: opening %+v steady %+v", fps, opening, steady)
		}
		t.Logf("fps=%v declared=%dk opening(0.5s)=%d/%d/%dk steady(2s)=%d/%d/%dk", fps, peak,
			opening.TargetKbps, opening.MaxrateKbps, opening.BufsizeKbps, steady.TargetKbps, steady.MaxrateKbps, steady.BufsizeKbps)
	}
}
