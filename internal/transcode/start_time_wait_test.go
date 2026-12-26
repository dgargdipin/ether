package transcode

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type startTimeIndexedInput struct {
	*testEncoderInput
	await func(ctx context.Context, call int) []core.KeyframePoint
	calls atomic.Int32
}

func (s *startTimeIndexedInput) AwaitInputKeyframes(ctx context.Context, _ string) []core.KeyframePoint {
	call := int(s.calls.Add(1))
	if s.await == nil {
		return nil
	}
	return s.await(ctx, call)
}

func hasPacketSampleProbe(calls [][]string) bool {
	for _, call := range calls {
		if strings.Contains(strings.Join(call, " "), "-read_intervals +0.000%+#1024") {
			return true
		}
	}
	return false
}

func TestStartHLSSkipsDoomedPacketSampleForHighBitrateShortenedOpening(t *testing.T) {
	inputURL := "http://127.0.0.1:9999/src/s/tok"

	t.Run("high bitrate 4K MKV with IndexedCopyOpening skips packet sample and checks landed keyframes without blocking", func(t *testing.T) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})
		secondWasNonBlocking := false
		lease := &startTimeIndexedInput{
			testEncoderInput: newTestEncoderInput(inputURL, false),
			await: func(ctx context.Context, call int) []core.KeyframePoint {
				if call == 2 {
					secondWasNonBlocking = ctx.Err() != nil
				}
				return nil
			},
		}
		decision := core.Decision{
			Kind:               core.DecisionRemux,
			VideoCopy:          true,
			VideoCodec:         "hevc",
			AudioCopy:          true,
			AudioCodec:         "eac3",
			AudioStream:        1,
			AudioChannels:      6,
			AudioSampleRate:    48000,
			SubtitleStream:     -1,
			Container:          ContainerMatroska,
			AndroidMatroskaHLS: true,
		}
		hs, err := m.StartHLS(t.Context(), core.HLSRequest{
			SessionID:          "mkv-skip-sample",
			InputURL:           inputURL,
			InputLease:         lease,
			Info:               copySampleSkipInfo(80000),
			Decision:           decision,
			IndexedCopyOpening: 3,
			LazyStart:          true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer hs.(*Session).Close()

		fr.mu.Lock()
		calls := append([][]string(nil), fr.probeCalls...)
		fr.mu.Unlock()
		if hasPacketSampleProbe(calls) {
			t.Fatalf("unexpected doomed packet sample probe on high-bitrate 4K MKV: %v", calls)
		}
		if got := lease.calls.Load(); got != 2 {
			t.Fatalf("AwaitInputKeyframes calls = %d, want 2 (initial wait + non-blocking landed check)", got)
		}
		if !secondWasNonBlocking {
			t.Fatal("second AwaitInputKeyframes call should be non-blocking (landedInputKeyframes)")
		}
	})

	t.Run("high bitrate 4K MKV adopts landed keyframes and shortens opening without spawning packet sample", func(t *testing.T) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})
		var landed []core.KeyframePoint
		for sec := 0; sec <= 20; sec += 2 {
			landed = append(landed, core.KeyframePoint{Time: time.Duration(sec) * time.Second})
		}
		lease := &startTimeIndexedInput{
			testEncoderInput: newTestEncoderInput(inputURL, false),
			await: func(ctx context.Context, call int) []core.KeyframePoint {
				if call == 1 {
					return nil
				}
				if ctx.Err() == nil {
					t.Error("expected non-blocking landedInputKeyframes check")
				}
				return landed
			},
		}
		decision := core.Decision{
			Kind:               core.DecisionRemux,
			VideoCopy:          true,
			VideoCodec:         "hevc",
			AudioCopy:          true,
			AudioCodec:         "eac3",
			AudioStream:        1,
			AudioChannels:      6,
			AudioSampleRate:    48000,
			SubtitleStream:     -1,
			Container:          ContainerMatroska,
			AndroidMatroskaHLS: true,
		}
		hs, err := m.StartHLS(t.Context(), core.HLSRequest{
			SessionID:          "mkv-adopt-landed",
			InputURL:           inputURL,
			InputLease:         lease,
			Info:               copySampleSkipInfo(80000),
			Decision:           decision,
			IndexedCopyOpening: 3,
			LazyStart:          true,
		})
		if err != nil {
			t.Fatal(err)
		}
		session := hs.(*Session)
		defer session.Close()

		fr.mu.Lock()
		calls := append([][]string(nil), fr.probeCalls...)
		fr.mu.Unlock()
		if hasPacketSampleProbe(calls) {
			t.Fatalf("unexpected doomed packet sample probe when adopting landed keyframes: %v", calls)
		}
		if len(session.info.Keyframes) != len(landed) {
			t.Fatalf("adopted keyframes = %d, want %d", len(session.info.Keyframes), len(landed))
		}
		if session.measuredMKV {
			t.Fatal("session stayed in measuredMKV despite adopting landed keyframes")
		}
		if session.plan == nil || session.plan.Dur(0) != 2*time.Second || session.plan.Dur(1) != 2*time.Second || session.plan.Dur(2) != 2*time.Second {
			t.Fatalf("expected shortened 2s opening cuts after adopting landed keyframes, got plan %+v", session.plan)
		}
	})

	t.Run("high bitrate 4K MPEGTS copy with shortened opening skips doomed packet sample", func(t *testing.T) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})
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
			Container:       ContainerMPEGTS,
		}
		hs, err := m.StartHLS(t.Context(), core.HLSRequest{
			SessionID:       "ts-shorten-skip-sample",
			InputURL:        inputURL,
			Info:            copySampleSkipInfo(80000),
			Decision:        decision,
			StartupSegments: 3,
			LazyStart:       true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer hs.(*Session).Close()

		fr.mu.Lock()
		calls := append([][]string(nil), fr.probeCalls...)
		fr.mu.Unlock()
		if hasPacketSampleProbe(calls) {
			t.Fatalf("unexpected doomed packet sample probe for high-bitrate shortened TS opening: %v", calls)
		}
	})
}
