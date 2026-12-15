package transcode

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func durPtr(d time.Duration) *time.Duration { return &d }
func boolPtr(b bool) *bool                  { return &b }

func TestContinuousCopyFarSeekSkipsRedundantProbes(t *testing.T) {
	const (
		origin = 1*time.Hour + 59*time.Minute + 35*time.Second + 710*time.Millisecond
		next   = origin + 5*time.Second
		seekAt = 1*time.Hour + 59*time.Minute + 38*time.Second
	)
	baseInfo := core.MediaInfo{
		Container:       "mp4",
		Duration:        2*time.Hour + 35*time.Minute,
		FormatStartTime: durPtr(0),
		BitrateKbps:     65000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, FrameRate: 23.976, BitDepth: 10, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020"},
			{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000},
		},
	}
	decision := core.Decision{
		Kind:            core.DecisionRemux,
		VideoCopy:       true,
		VideoCodec:      "hevc",
		AudioCopy:       true,
		AudioCodec:      "eac3",
		AudioStream:     1,
		AudioChannels:   6,
		AudioSampleRate: 48000,
		SubtitleStream:  -1,
		Container:       ContainerFMP4,
	}
	csvOrigin := "packet,7175.710000,7175.626667,K__\n" +
		"packet,7175.751708,7175.668375,___\n" +
		"packet,7180.710000,7180.626667,K__\n" +
		"format,0.000000\n"

	t.Run("indexed MP4 stss local copy uses zero ffprobe calls", func(t *testing.T) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})
		info := baseInfo
		info.KeyframesSource = core.KeyframeIndexMP4STSS
		info.Keyframes = []core.KeyframePoint{
			{Offset: 4096, Time: 0},
			{Offset: 58925776896, Time: origin},
			{Offset: 58965776896, Time: next},
		}
		hs, err := m.StartHLS(t.Context(), core.HLSRequest{
			SessionID:           "vela-indexed-farseek",
			InputURL:            "http://127.0.0.1:9999/src/s/tok",
			Info:                info,
			Decision:            decision,
			StartOffset:         seekAt,
			LazyStart:           true,
			Continuous:          true,
			AdaptiveHLS:         true,
			AdaptiveUnavailable: "local_video_copy",
		})
		if err != nil {
			t.Fatal(err)
		}
		s := hs.(*Session)
		defer s.Close()
		if len(fr.probeCalls) != 0 {
			t.Fatalf("expected 0 ffprobe calls for indexed copy seek, got %d: %v", len(fr.probeCalls), fr.probeCalls)
		}
		if s.TimelineOrigin() != origin {
			t.Fatalf("TimelineOrigin = %v, want %v", s.TimelineOrigin(), origin)
		}
		if got := s.plan.Dur(0); got != next-origin {
			t.Fatalf("opening segment duration = %v, want %v", got, next-origin)
		}
	})

	t.Run("unindexed far seek runs only direct copy-origin probe with default limits and skips sampleCopyIndex", func(t *testing.T) {
		fr := newFakeRunner()
		fr.probeJSON = []string{csvOrigin}
		m := newTestManager(t, fr, config.Transcode{})
		hs, err := m.StartHLS(t.Context(), core.HLSRequest{
			SessionID:           "vela-unindexed-farseek",
			InputURL:            "http://127.0.0.1:9999/src/s/tok",
			Info:                baseInfo,
			Decision:            decision,
			StartOffset:         seekAt,
			LazyStart:           true,
			Continuous:          true,
			AdaptiveHLS:         true,
			AdaptiveUnavailable: "local_video_copy",
		})
		if err != nil {
			t.Fatal(err)
		}
		s := hs.(*Session)
		defer s.Close()
		if len(fr.probeCalls) != 1 {
			t.Fatalf("expected exactly 1 ffprobe call (copy origin only, no sampleCopyIndex), got %d: %v", len(fr.probeCalls), fr.probeCalls)
		}
		joined := strings.Join(fr.probeCalls[0], " ")
		if !strings.Contains(joined, "-read_intervals +7178.000%+6.500") {
			t.Fatalf("expected direct MP4 read_intervals +7178.000%%+6.500, got: %s", joined)
		}
		if strings.Contains(joined, "-probesize") || strings.Contains(joined, "-analyzeduration") {
			t.Fatalf("unproven MP4 must keep default probe limits, got: %s", joined)
		}
		if s.TimelineOrigin() != origin {
			t.Fatalf("TimelineOrigin = %v, want %v", s.TimelineOrigin(), origin)
		}
		if got := s.plan.Dur(0); got != next-origin {
			t.Fatalf("opening segment duration = %v, want %v", got, next-origin)
		}
	})

	t.Run("unindexed adaptive far seek skips impossible complete-title sampleCopyIndex", func(t *testing.T) {
		fr := newFakeRunner()
		fr.probeJSON = []string{csvOrigin}
		m := newTestManager(t, fr, config.Transcode{})
		hs, err := m.StartHLS(t.Context(), core.HLSRequest{
			SessionID:         "vela-adaptive-farseek",
			InputURL:          "http://127.0.0.1:9999/src/s/tok",
			Info:              baseInfo,
			Decision:          decision,
			StartOffset:       seekAt,
			LazyStart:         true,
			Continuous:        true,
			AdaptiveHLS:       true,
			AdaptiveEncodeTop: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		s := hs.(*Session)
		defer s.Close()
		if len(fr.probeCalls) != 1 {
			t.Fatalf("expected exactly 1 ffprobe call on adaptive far seek, got %d: %v", len(fr.probeCalls), fr.probeCalls)
		}
	})

	t.Run("unindexed long-GOP retry extends forward using copyOriginSeek", func(t *testing.T) {
		fr := newFakeRunner()
		fr.probeJSON = []string{
			// First 6.5s window sees origin but GOP is 10s so next is outside window.
			"packet,7175.710000,7175.626667,K__\nformat,0.000000\n",
			"packet,7175.710000,7175.626667,K__\npacket,7185.710000,7185.626667,K__\nformat,0.000000\n",
		}
		m := newTestManager(t, fr, config.Transcode{})
		hs, err := m.StartHLS(t.Context(), core.HLSRequest{
			SessionID:           "vela-longgop-farseek",
			InputURL:            "http://127.0.0.1:9999/src/s/tok",
			Info:                baseInfo,
			Decision:            decision,
			StartOffset:         seekAt,
			LazyStart:           true,
			Continuous:          true,
			AdaptiveHLS:         true,
			AdaptiveUnavailable: "local_video_copy",
		})
		if err != nil {
			t.Fatal(err)
		}
		s := hs.(*Session)
		defer s.Close()
		if len(fr.probeCalls) != 2 {
			t.Fatalf("expected 2 copy-origin attempts (no sampleCopyIndex), got %d: %v", len(fr.probeCalls), fr.probeCalls)
		}
		second := strings.Join(fr.probeCalls[1], " ")
		if !strings.Contains(second, "-read_intervals +7175.711%+20.000") {
			t.Fatalf("expected retry from copyOriginSeek(origin) +7175.711%%+20.000, got: %s", second)
		}
		if got := s.plan.Dur(0); got != 10*time.Second {
			t.Fatalf("opening segment duration = %v, want 10s", got)
		}
	})

	t.Run("sparse or shifted index falls back to ffprobe", func(t *testing.T) {
		sparse := baseInfo
		sparse.KeyframesSource = core.KeyframeIndexMP4STSS
		sparse.Keyframes = []core.KeyframePoint{
			{Offset: 4096, Time: 0},
			{Offset: 58925776896, Time: origin},
			{Offset: 59925776896, Time: origin + 60*time.Second},
		}
		if _, ok := indexedCopyOrigin(sparse, seekAt); ok {
			t.Fatal("sparse keyframe index (>20s GOP) should fall back to ffprobe")
		}
		shifted := baseInfo
		shifted.KeyframesSource = core.KeyframeIndexMP4STSS
		shifted.Keyframes = []core.KeyframePoint{
			{Offset: 4096, Time: 5 * time.Second},
			{Offset: 58925776896, Time: origin},
			{Offset: 58965776896, Time: next},
		}
		if _, ok := indexedCopyOrigin(shifted, seekAt); ok {
			t.Fatal("shifted keyframe index (first keyframe >100ms) should fall back to ffprobe")
		}
	})
}

func TestIndexedCopyOriginRebasesFormatStartTime(t *testing.T) {
	base := core.MediaInfo{
		Container:       "mp4",
		Duration:        30 * time.Second,
		KeyframesSource: core.KeyframeIndexMP4STSS,
	}

	t.Run("positive start_time rebases down to start_at_zero clock", func(t *testing.T) {
		info := base
		info.FormatStartTime = durPtr(493991 * time.Microsecond)
		info.Keyframes = []core.KeyframePoint{
			{Offset: 100, Time: 500 * time.Millisecond},
			{Offset: 200, Time: 2502 * time.Millisecond},
			{Offset: 300, Time: 4504 * time.Millisecond},
		}
		got, ok := indexedCopyOrigin(info, 3*time.Second)
		if !ok {
			t.Fatal("expected indexedCopyOrigin to succeed with known positive FormatStartTime")
		}
		wantOrigin := 2502*time.Millisecond - 493991*time.Microsecond
		wantNext := 4504*time.Millisecond - 493991*time.Microsecond
		if got.origin != wantOrigin || got.next != wantNext {
			t.Fatalf("got (%v, %v), want (%v, %v)", got.origin, got.next, wantOrigin, wantNext)
		}
	})

	t.Run("sub-millisecond ffprobe rounding clamps first keyframe to zero", func(t *testing.T) {
		info := base
		info.FormatStartTime = durPtr(83417 * time.Microsecond)
		info.Keyframes = []core.KeyframePoint{
			{Offset: 100, Time: 83416666 * time.Nanosecond},
			{Offset: 200, Time: 2085416666 * time.Nanosecond},
			{Offset: 300, Time: 4087416666 * time.Nanosecond},
		}
		got, ok := indexedCopyOrigin(info, 0)
		if !ok {
			t.Fatal("expected sub-ms rounding difference to succeed")
		}
		if got.origin != 0 {
			t.Fatalf("origin = %v, want 0", got.origin)
		}
		wantNext := 2085416666*time.Nanosecond - 83417*time.Microsecond
		if got.next != wantNext {
			t.Fatalf("next = %v, want %v", got.next, wantNext)
		}
	})

	t.Run("negative start_time rebases up to start_at_zero clock", func(t *testing.T) {
		info := base
		info.FormatStartTime = durPtr(-62 * time.Millisecond)
		info.Keyframes = []core.KeyframePoint{
			{Offset: 100, Time: 0},
			{Offset: 200, Time: 5 * time.Second},
			{Offset: 300, Time: 10 * time.Second},
		}
		got, ok := indexedCopyOrigin(info, 7*time.Second)
		if !ok {
			t.Fatal("expected indexedCopyOrigin to succeed with negative FormatStartTime")
		}
		if got.origin != 5062*time.Millisecond || got.next != 10062*time.Millisecond {
			t.Fatalf("got (%v, %v), want (5.062s, 10.062s)", got.origin, got.next)
		}
	})

	t.Run("unknown FormatStartTime refuses fast path", func(t *testing.T) {
		info := base
		info.FormatStartTime = nil
		info.Keyframes = []core.KeyframePoint{
			{Offset: 100, Time: 0},
			{Offset: 200, Time: 5 * time.Second},
			{Offset: 300, Time: 10 * time.Second},
		}
		if _, ok := indexedCopyOrigin(info, 7*time.Second); ok {
			t.Fatal("indexedCopyOrigin must refuse when FormatStartTime is nil")
		}
	})
}

func TestIndexedCopyOriginRequiresMP4STSSProvenance(t *testing.T) {
	kfs := []core.KeyframePoint{
		{Offset: 100, Time: 0},
		{Offset: 200, Time: 5 * time.Second},
		{Offset: 300, Time: 10 * time.Second},
	}
	cases := []struct {
		name      string
		container string
		source    core.KeyframeIndexSource
		wantOK    bool
	}{
		{name: "mp4 stss accepted", container: "mp4", source: core.KeyframeIndexMP4STSS, wantOK: true},
		{name: "mov stss accepted", container: "mov", source: core.KeyframeIndexMP4STSS, wantOK: true},
		{name: "mkv cues refused", container: "mkv", source: core.KeyframeIndexMKVCues, wantOK: false},
		{name: "mp4 sidx refused", container: "mp4", source: core.KeyframeIndexMP4SIDX, wantOK: false},
		{name: "mp4 unknown provenance refused", container: "mp4", source: "", wantOK: false},
		{name: "mkv claiming stss refused", container: "mkv", source: core.KeyframeIndexMP4STSS, wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := core.MediaInfo{
				Container:       tc.container,
				Duration:        30 * time.Second,
				FormatStartTime: durPtr(0),
				Keyframes:       kfs,
				KeyframesSource: tc.source,
			}
			_, ok := indexedCopyOrigin(info, 7*time.Second)
			if ok != tc.wantOK {
				t.Fatalf("indexedCopyOrigin(%s, %q) = %v, want %v", tc.container, tc.source, ok, tc.wantOK)
			}
		})
	}
}

func TestContinuousCopyOriginProbeLimitsScope(t *testing.T) {
	csv := "packet,10.000000,9.916667,K__\npacket,15.000000,14.916667,K__\nformat,0.000000\n"
	streams := []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Width: 1920, Height: 1080, FrameRate: 24},
		{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000},
	}
	cases := []struct {
		name        string
		info        core.MediaInfo
		wantBounded bool
	}{
		{
			name: "non-fragmented MP4 stss uses bounded probe",
			info: core.MediaInfo{
				Container:       "mp4",
				Duration:        time.Minute,
				Streams:         streams,
				KeyframesSource: core.KeyframeIndexMP4STSS,
			},
			wantBounded: true,
		},
		{
			name: "native-probed full-moov MP4 uses bounded probe",
			info: core.MediaInfo{
				Container:             "mp4",
				Duration:              time.Minute,
				Streams:               streams,
				Has64bitOffsets:       boolPtr(true),
				OptimizedForStreaming: boolPtr(true),
			},
			wantBounded: true,
		},
		{
			name: "fragmented MP4 sidx keeps default probe limits",
			info: core.MediaInfo{
				Container:       "mp4",
				Duration:        time.Minute,
				Streams:         streams,
				KeyframesSource: core.KeyframeIndexMP4SIDX,
			},
			wantBounded: false,
		},
		{
			name: "unproven MP4 keeps default probe limits",
			info: core.MediaInfo{
				Container: "mp4",
				Duration:  time.Minute,
				Streams:   streams,
			},
			wantBounded: false,
		},
		{
			name: "MKV cues keeps default probe limits",
			info: core.MediaInfo{
				Container:       "mkv",
				Duration:        time.Minute,
				Streams:         streams,
				KeyframesSource: core.KeyframeIndexMKVCues,
			},
			wantBounded: false,
		},
		{
			name: "MPEG-TS keeps default probe limits",
			info: core.MediaInfo{
				Container: "mpegts",
				Duration:  time.Minute,
				Streams:   streams,
			},
			wantBounded: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fr := newFakeRunner()
			fr.probeJSON = []string{csv}
			m := newTestManager(t, fr, config.Transcode{})
			got, err := m.continuousCopyOrigin(t.Context(), runSpec{
				Input: "http://127.0.0.1:9999/src/s/tok",
				Info:  tc.info,
				Start: 12 * time.Second,
			}, nil)
			if err != nil {
				t.Fatalf("continuousCopyOrigin: %v", err)
			}
			if got.origin != 10*time.Second || got.next != 15*time.Second {
				t.Fatalf("got (%v, %v), want (10s, 15s)", got.origin, got.next)
			}
			if len(fr.probeCalls) != 1 {
				t.Fatalf("expected 1 probe call, got %d", len(fr.probeCalls))
			}
			joined := strings.Join(fr.probeCalls[0], " ")
			hasBounded := strings.Contains(joined, "-probesize 524288") && strings.Contains(joined, "-analyzeduration 500000")
			hasAnyLimit := strings.Contains(joined, "-probesize") || strings.Contains(joined, "-analyzeduration")
			if tc.wantBounded && !hasBounded {
				t.Fatalf("expected bounded probe limits, got: %s", joined)
			}
			if !tc.wantBounded && hasAnyLimit {
				t.Fatalf("expected default probe limits (no -probesize/-analyzeduration), got: %s", joined)
			}
		})
	}
}

func TestContinuousCopyOriginRetryRoundsFractionalOrigin(t *testing.T) {
	fr := newFakeRunner()
	fr.probeJSON = []string{
		// First window measures fractional-ms origin 13.380033s, but 10s GOP puts next outside +6.5s.
		"packet,13.380033,13.296616,K__\nformat,0.000000\n",
		"packet,13.380033,13.296616,K__\npacket,23.380033,23.296616,K__\nformat,0.000000\n",
	}
	m := newTestManager(t, fr, config.Transcode{})
	got, err := m.continuousCopyOrigin(t.Context(), runSpec{
		Input: "http://127.0.0.1:9999/src/s/tok",
		Info: core.MediaInfo{
			Container: "mkv",
			Duration:  time.Minute,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, FrameRate: 23.976},
			},
		},
		Start: 15 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("continuousCopyOrigin: %v", err)
	}
	if len(fr.probeCalls) != 2 {
		t.Fatalf("expected 2 probe calls, got %d", len(fr.probeCalls))
	}
	second := strings.Join(fr.probeCalls[1], " ")
	// Truncation to +13.380 would seek 33us before the 13.380033s keyframe and
	// snap back to the prior GOP; copyOriginSeek rounds forward to +13.382.
	if !strings.Contains(second, "-read_intervals +13.382%+20.000") {
		t.Fatalf("expected retry interval +13.382%%+20.000, got: %s", second)
	}
	if got.origin != 13380033*time.Microsecond || got.next != 23380033*time.Microsecond {
		t.Fatalf("got (%v, %v), want (13.380033s, 23.380033s)", got.origin, got.next)
	}
}

func TestParseProbeFormatStartTime(t *testing.T) {
	cases := []struct {
		raw  string
		want *time.Duration
	}{
		{raw: `"0.000000"`, want: durPtr(0)},
		{raw: `"0.061000"`, want: durPtr(61 * time.Millisecond)},
		{raw: `"-0.062000"`, want: durPtr(-62 * time.Millisecond)},
		{raw: `"N/A"`, want: nil},
		{raw: `""`, want: nil},
	}
	for _, tc := range cases {
		doc := `{"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","start_time":` + tc.raw + `,"duration":"10.000000","size":"1000"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1920,"height":1080}]}`
		info, err := ParseProbe([]byte(doc))
		if err != nil {
			t.Fatalf("ParseProbe(%s): %v", tc.raw, err)
		}
		if tc.want == nil {
			if info.FormatStartTime != nil {
				t.Fatalf("ParseProbe(%s).FormatStartTime = %v, want nil", tc.raw, *info.FormatStartTime)
			}
			continue
		}
		if info.FormatStartTime == nil || *info.FormatStartTime != *tc.want {
			t.Fatalf("ParseProbe(%s).FormatStartTime = %v, want %v", tc.raw, info.FormatStartTime, *tc.want)
		}
	}
}
