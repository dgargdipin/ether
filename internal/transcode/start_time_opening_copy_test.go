package transcode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func uniformKeyframes(total, step time.Duration) []core.KeyframePoint {
	var pts []core.KeyframePoint
	for at := time.Duration(0); at < total; at += step {
		pts = append(pts, core.KeyframePoint{Time: at, Offset: int64(at / time.Millisecond)})
	}
	return pts
}

func TestIndexedCopyOpeningFMP4AndMatroska(t *testing.T) {
	const inputURL = "http://127.0.0.1:9999/src/opening/tok"

	baseDecision := func(container string) core.Decision {
		return core.Decision{
			Kind:            core.DecisionRemux,
			VideoCopy:       true,
			VideoCodec:      "hevc",
			AudioCopy:       true,
			AudioCodec:      "eac3",
			AudioStream:     1,
			AudioChannels:   6,
			AudioSampleRate: 48000,
			SubtitleStream:  -1,
			Container:       container,
		}
	}

	verifiedInfo := func(total, step time.Duration, src core.KeyframeIndexSource) core.MediaInfo {
		info := copySampleSkipInfo(80000)
		info.Duration = total
		info.Keyframes = uniformKeyframes(total, step)
		info.KeyframesSource = src
		return info
	}

	t.Run("verified container-indexed fMP4 copy shortens opening on one continuous run with >=3 VOD segments and single init", func(t *testing.T) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})
		info := verifiedInfo(60*time.Second, 1500*time.Millisecond, core.KeyframeIndexMKVCues)

		hs, err := m.StartHLS(t.Context(), core.HLSRequest{
			SessionID:          "fmp4-indexed-opening",
			InputURL:           inputURL,
			Info:               info,
			Decision:           baseDecision(ContainerFMP4),
			IndexedCopyOpening: 3,
			LazyStart:          true,
		})
		if err != nil {
			t.Fatal(err)
		}
		s := hs.(*Session)
		defer s.Close()

		if s.plan == nil || !s.plan.shortOpening || !s.plan.Keyframed() {
			t.Fatalf("expected shortOpening+Keyframed plan, got %+v", s.plan)
		}
		if s.plan.rampSegs != 0 || s.plan.NextChange(0) != -1 {
			t.Fatalf("expected single continuous copy run without ramp switch, got rampSegs=%d nextChange=%d", s.plan.rampSegs, s.plan.NextChange(0))
		}
		if s.startupSegments != 1 {
			t.Fatalf("startupSegments = %d, want 1", s.startupSegments)
		}
		if s.plan.Total() < 4 {
			t.Fatalf("plan.Total() = %d, want >= 4 (>=3 segments in first VOD playlist)", s.plan.Total())
		}
		for i := range 3 {
			if got := s.plan.Dur(i); got != 1500*time.Millisecond {
				t.Errorf("plan.Dur(%d) = %v, want 1.5s", i, got)
			}
			if got := s.plan.ModeAt(i); got != ModeCopy {
				t.Errorf("plan.ModeAt(%d) = %v, want ModeCopy", i, got)
			}
		}
		if got := s.plan.Dur(3); got != 4500*time.Millisecond {
			t.Errorf("plan.Dur(3) = %v, want 4.5s (4s snapped to 1.5s GOP grid)", got)
		}
		if !s.openingNote.shortened || s.openingNote.plan != openingShortenedCopy {
			t.Errorf("openingNote = %+v, want shortened=%v plan=%q", s.openingNote, true, openingShortenedCopy)
		}

		// Verify first playlist response immediately serves VOD with >=3 segments,
		// single matching init.mp4, and zero discontinuities (Chrome native HLS + hls.js invariant).
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/index.m3u8", nil)
		hs.ServePlaylist(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("ServePlaylist status = %d, want 200", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "#EXT-X-PLAYLIST-TYPE:VOD\n") || !strings.Contains(body, "#EXT-X-ENDLIST\n") {
			t.Fatalf("expected full VOD playlist with ENDLIST on first response:\n%s", body)
		}
		if got := strings.Count(body, "#EXT-X-MAP:"); got != 1 || !strings.Contains(body, `init.mp4"`) {
			t.Fatalf("expected single init.mp4 MAP, got %d:\n%s", got, body)
		}
		if strings.Contains(body, "#EXT-X-DISCONTINUITY") {
			t.Fatalf("unexpected discontinuity in single-run shortened fMP4 copy playlist:\n%s", body)
		}
		if segs := strings.Count(body, "#EXTINF:"); segs < 4 {
			t.Fatalf("first playlist segment count = %d, want >= 4:\n%s", segs, body)
		}
	})

	t.Run("strict keyframe snap keeps >12s GOP on verified keyframe with no mid-GOP fMP4 cut", func(t *testing.T) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})
		info := copySampleSkipInfo(80000)
		info.Duration = 40 * time.Second
		info.KeyframesSource = core.KeyframeIndexMP4STSS
		// Short 2s opening GOPs followed by a 20s GOP (exceeds 12s snapDriftSegments limit).
		info.Keyframes = []core.KeyframePoint{
			{Time: 0},
			{Time: 2 * time.Second},
			{Time: 4 * time.Second},
			{Time: 6 * time.Second},
			{Time: 26 * time.Second},
			{Time: 30 * time.Second},
			{Time: 34 * time.Second},
			{Time: 38 * time.Second},
		}

		hs, err := m.StartHLS(t.Context(), core.HLSRequest{
			SessionID:          "fmp4-strict-long-gop",
			InputURL:           inputURL,
			Info:               info,
			Decision:           baseDecision(ContainerFMP4),
			IndexedCopyOpening: 3,
			LazyStart:          true,
		})
		if err != nil {
			t.Fatal(err)
		}
		s := hs.(*Session)
		defer s.Close()

		if !s.openingNote.shortened {
			t.Fatalf("expected shortened opening, got %+v", s.openingNote)
		}
		if got := s.plan.Dur(3); got != 20*time.Second {
			t.Fatalf("plan.Dur(3) = %v, want 20s (strict keyframe snap, no mid-GOP cut)", got)
		}
		kfSet := map[time.Duration]bool{0: true, info.Duration: true}
		for _, kf := range info.Keyframes {
			kfSet[kf.Time] = true
		}
		for i := 0; i < s.plan.Total(); i++ {
			if st := s.plan.Start(i); !kfSet[st] {
				t.Errorf("segment %d starts at non-keyframe %v (durs=%v)", i, st, s.plan.durs)
			}
		}
	})

	t.Run("verified non-Android Matroska copy also shortens opening", func(t *testing.T) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})
		info := verifiedInfo(60*time.Second, 2*time.Second, core.KeyframeIndexMKVCues)

		hs, err := m.StartHLS(t.Context(), core.HLSRequest{
			SessionID:          "mkv-non-android-opening",
			InputURL:           inputURL,
			Info:               info,
			Decision:           baseDecision(ContainerMatroska),
			IndexedCopyOpening: 3,
			LazyStart:          true,
		})
		if err != nil {
			t.Fatal(err)
		}
		s := hs.(*Session)
		defer s.Close()

		if s.plan == nil || !s.openingNote.shortened || s.plan.Dur(0) != 2*time.Second || s.plan.Dur(1) != 2*time.Second || s.plan.Dur(2) != 2*time.Second || s.plan.Dur(3) != 4*time.Second {
			t.Fatalf("unexpected non-Android MKV opening plan: note=%+v durs=%v", s.openingNote, s.plan)
		}
	})

	t.Run("high bitrate fMP4 copy adopts full landed keyframes and shortens opening without packet sample", func(t *testing.T) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})
		info := copySampleSkipInfo(80000)
		info.Duration = 60 * time.Second
		landed := uniformKeyframes(info.Duration, 2*time.Second)
		lease := &startTimeIndexedInput{
			testEncoderInput: newTestEncoderInput(inputURL, false),
			await: func(ctx context.Context, _ int) []core.KeyframePoint {
				if ctx.Err() == nil {
					t.Error("expected non-blocking landedInputKeyframes check for fMP4")
				}
				return landed
			},
		}

		hs, err := m.StartHLS(t.Context(), core.HLSRequest{
			SessionID:          "fmp4-landed-opening",
			InputURL:           inputURL,
			InputLease:         lease,
			Info:               info,
			Decision:           baseDecision(ContainerFMP4),
			IndexedCopyOpening: 3,
			LazyStart:          true,
		})
		if err != nil {
			t.Fatal(err)
		}
		s := hs.(*Session)
		defer s.Close()

		fr.mu.Lock()
		calls := append([][]string(nil), fr.probeCalls...)
		fr.mu.Unlock()
		if hasPacketSampleProbe(calls) {
			t.Fatalf("unexpected doomed packet sample probe on high-bitrate fMP4 copy: %v", calls)
		}
		if !s.openingNote.shortened || s.plan == nil || s.plan.Dur(0) != 2*time.Second || s.plan.Dur(1) != 2*time.Second || s.plan.Dur(2) != 2*time.Second || s.plan.Dur(3) != 4*time.Second {
			t.Fatalf("expected shortened 2s fMP4 opening after landed keyframes, got note=%+v plan=%+v", s.openingNote, s.plan)
		}
	})

	t.Run("guards keep steady timeline when invariants are unmet", func(t *testing.T) {
		info2s := verifiedInfo(60*time.Second, 2*time.Second, core.KeyframeIndexMKVCues)
		info5s := verifiedInfo(60*time.Second, 5*time.Second, core.KeyframeIndexMKVCues)

		infoUnverified := copySampleSkipInfo(80000)
		infoUnverified.Duration = 60 * time.Second
		infoUnverified.Keyframes = uniformKeyframes(60*time.Second, 2*time.Second)
		infoUnverified.KeyframesSource = ""

		infoTruncated := copySampleSkipInfo(80000)
		infoTruncated.Duration = 2 * time.Hour
		infoTruncated.Keyframes = uniformKeyframes(60*time.Second, 2*time.Second)
		infoTruncated.KeyframesSource = core.KeyframeIndexMKVCues

		shiftedStart := 1500 * time.Millisecond
		infoShifted := verifiedInfo(60*time.Second, 2*time.Second, core.KeyframeIndexMP4STSS)
		infoShifted.FormatStartTime = &shiftedStart

		infoShortClip := verifiedInfo(12*time.Second, 2*time.Second, core.KeyframeIndexMP4STSS)

		infoLive := verifiedInfo(60*time.Second, 2*time.Second, core.KeyframeIndexMKVCues)
		infoLive.Duration = 0

		audioTranscode := baseDecision(ContainerFMP4)
		audioTranscode.AudioCopy = false
		audioTranscode.AudioCodec = "aac"

		cases := []struct {
			name    string
			cfg     config.Transcode
			req     core.HLSRequest
			minSeg0 time.Duration
		}{
			{
				name: "not opted in",
				req: core.HLSRequest{
					SessionID: "fmp4-opt-out", InputURL: inputURL, Info: info2s,
					Decision: baseDecision(ContainerFMP4), LazyStart: true,
				},
				minSeg0: 4 * time.Second,
			},
			{
				name: "unverified keyframes source rejected on fMP4",
				req: core.HLSRequest{
					SessionID: "fmp4-unverified-kf", InputURL: inputURL, Info: infoUnverified,
					Decision: baseDecision(ContainerFMP4), IndexedCopyOpening: 3, LazyStart: true,
				},
				minSeg0: 4 * time.Second,
			},
			{
				name: "truncated container index rejected on fMP4",
				req: core.HLSRequest{
					SessionID: "fmp4-truncated-kf", InputURL: inputURL, Info: infoTruncated,
					Decision: baseDecision(ContainerFMP4), IndexedCopyOpening: 3, LazyStart: true,
				},
				minSeg0: 4 * time.Second,
			},
			{
				name: "non-zero FormatStartTime rejected on fMP4",
				req: core.HLSRequest{
					SessionID: "fmp4-shifted-start", InputURL: inputURL, Info: infoShifted,
					Decision: baseDecision(ContainerFMP4), IndexedCopyOpening: 3, LazyStart: true,
				},
				minSeg0: 4 * time.Second,
			},
			{
				name: "short clip <=12s rejected so first playlist always keeps >=4 segments",
				req: core.HLSRequest{
					SessionID: "fmp4-short-clip", InputURL: inputURL, Info: infoShortClip,
					Decision: baseDecision(ContainerFMP4), IndexedCopyOpening: 3, LazyStart: true,
				},
				minSeg0: 4 * time.Second,
			},
			{
				name: "live input never shortens opening",
				req: core.HLSRequest{
					SessionID: "fmp4-live", InputURL: inputURL, Info: infoLive,
					Decision: baseDecision(ContainerFMP4), IndexedCopyOpening: 3, LiveInput: true, LazyStart: true,
				},
				minSeg0: 4 * time.Second,
			},
			{
				name: "remux with audio transcode already shortened to 2s does not double-shorten",
				cfg:  config.Transcode{FastStart: true, FastStartSegment: config.Duration(2 * time.Second)},
				req: core.HLSRequest{
					SessionID: "fmp4-remux-audio", InputURL: inputURL, Info: info2s,
					Decision: audioTranscode, IndexedCopyOpening: 3, LazyStart: true,
				},
				minSeg0: 2 * time.Second,
			},
			{
				name: "non-zero start offset",
				req: core.HLSRequest{
					SessionID: "fmp4-seek", InputURL: inputURL, Info: info2s,
					Decision: baseDecision(ContainerFMP4), StartOffset: 20 * time.Second,
					IndexedCopyOpening: 3, LazyStart: true,
				},
				minSeg0: 4 * time.Second,
			},
			{
				name: "explicit segment duration",
				req: core.HLSRequest{
					SessionID: "fmp4-segdur", InputURL: inputURL, Info: info2s,
					Decision: baseDecision(ContainerFMP4), SegmentDuration: 4 * time.Second,
					IndexedCopyOpening: 3, LazyStart: true,
				},
				minSeg0: 4 * time.Second,
			},
			{
				name: "MPEG-TS container ignores IndexedCopyOpening",
				req: core.HLSRequest{
					SessionID: "ts-indexed-ignored", InputURL: inputURL, Info: info2s,
					Decision: baseDecision(ContainerMPEGTS), IndexedCopyOpening: 3, LazyStart: true,
				},
				minSeg0: 4 * time.Second,
			},
			{
				name: "non-adaptive quality ladder (QualityRungs) excluded",
				req: core.HLSRequest{
					SessionID: "fmp4-quality-rungs", InputURL: inputURL, Info: info2s,
					Decision: baseDecision(ContainerFMP4), IndexedCopyOpening: 3, QualityRungs: true, LazyStart: true,
				},
				minSeg0: 4 * time.Second,
			},
			{
				name: "long GOPs cannot shorten below 4s steady grid",
				req: core.HLSRequest{
					SessionID: "fmp4-long-gop", InputURL: inputURL, Info: info5s,
					Decision: baseDecision(ContainerFMP4), IndexedCopyOpening: 3, LazyStart: true,
				},
				minSeg0: 4 * time.Second,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fr := newFakeRunner()
				m := newTestManager(t, fr, tc.cfg)
				hs, err := m.StartHLS(t.Context(), tc.req)
				if err != nil {
					t.Fatal(err)
				}
				s := hs.(*Session)
				defer s.Close()

				if s.openingNote.shortened {
					t.Fatalf("expected openingNote.shortened=false, got %+v (durs=%v)", s.openingNote, s.plan.durs)
				}
				if s.plan != nil && s.plan.Total() > 0 && s.plan.Dur(0) < tc.minSeg0 {
					t.Fatalf("expected steady >=%v seg0, got %v", tc.minSeg0, s.plan.Dur(0))
				}
			})
		}
	})
}
