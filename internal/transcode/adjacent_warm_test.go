package transcode

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestWarmRungReplacementAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, hint, detail                   string
		serving, handoff, cooldown, replaced bool
	}{
		{name: "different rung", hint: "720p", detail: "no_slot", replaced: true},
		{name: "same rung", hint: "1080p", detail: "warm_in_flight"},
		{name: "serving media", hint: "720p", detail: "warm_in_flight", serving: true},
		{name: "handoff", hint: "720p", detail: "handoff", handoff: true},
		{name: "cooldown", hint: "720p", detail: "cooldown", cooldown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			drained := make(chan struct{})
			close(drained)
			warm := &adjacentRungWarm{track: 1, origin: clientRungWarm, ctx: ctx, cancel: cancel, done: drained, serving: tc.serving}
			s := &Session{
				// Deny new slots to isolate whether WarmRung cancels the old
				// warm and reaches fresh admission.
				m: &Manager{closed: true}, velaRungSwitch: true, adaptiveHLS: true,
				container: ContainerFMP4, total: 30, adjacentWarm: warm,
				sessionInput:      sessionInput{info: core.MediaInfo{Streams: []core.StreamInfo{{Type: "video"}}}},
				sessionEncoding:   sessionEncoding{cur: &run{track: 0}},
				sessionDelivery:   sessionDelivery{changed: make(chan struct{})},
				sessionAdaptation: sessionAdaptation{plan: &Timeline{}, rungs: []rung{{id: "base"}, {id: "1080p"}, {id: "720p"}}},
				ladderSpeeds:      map[int]ladderSpeedSample{2: {admission: ladderAdmissionSpeed}},
			}
			if tc.handoff {
				s.handoff = &run{}
			}
			if tc.cooldown {
				s.lastWarmReplacement = s.m.now()
			}
			reason, detail := s.WarmRung(t.Context(), tc.hint)
			if reason != "warm_unavailable" || detail != tc.detail {
				t.Fatalf("WarmRung = %q, %q, want warm_unavailable, %s", reason, detail, tc.detail)
			}
			if canceled := ctx.Err() != nil; canceled != tc.replaced {
				t.Fatalf("old warm canceled = %t, want %t", canceled, tc.replaced)
			}
		})
	}
}

func TestWarmRungPromotesBeforeTargetIsPublished(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	proc := &fakeProc{paused: true, resumed: make(chan struct{})}
	warmed := &run{track: 1, seq: 7, startSeg: 3, maxDone: 4, produced: 2, proc: proc, paused: true}
	warm := &adjacentRungWarm{track: 1, origin: clientRungWarm, segment: 3, through: 4, ctx: ctx, cancel: cancel}
	s := &Session{
		m:   &Manager{opts: options{restartAhead: 4 * time.Second}},
		log: slog.Default(), velaRungSwitch: true, adaptiveHLS: true, segDur: 2 * time.Second,
		sessionDelivery: sessionDelivery{changed: make(chan struct{})},
		sessionEncoding: sessionEncoding{cur: &run{track: 0, finished: true}, runSeq: 6},
	}

	const target = 11
	attempted := false
	if waiting, _ := s.adaptiveRungDemandLocked(1, target, false, &attempted); waiting {
		t.Fatal("segment demand waited without a warm or live foreground run")
	}
	s.adjacentWarm = warm
	if waiting, _ := s.adaptiveRungDemandLocked(1, warm.segment+s.restartLimit(), false, &attempted); !waiting || s.cur == warmed {
		t.Fatal("segment GET fell through while the matching warm was launching")
	}
	warm.run = warmed
	warm.segmentsPerSecond = 1
	if waiting, _ := s.adaptiveRungDemandLocked(1, target, false, &attempted); !waiting || s.cur != warmed ||
		s.adjacentWarm != nil || s.runSeq != warmed.seq || warmed.paused {
		t.Fatal("segment GET did not take over and resume the existing warm encoder")
	}
	if s.needsRestartLocked(target) {
		t.Fatal("promoted encoder was discarded before it could reach segment 11")
	}
	if !s.needsRestartLocked(target + 1) {
		t.Fatal("a separate forward seek lost its normal restart behavior")
	}

	for _, tc := range []struct {
		name   string
		origin rungWarmOrigin
		rate   float64
		target int
	}{
		{name: "far client seek", origin: clientRungWarm, rate: 1, target: 400},
		{name: "far automatic seek", origin: automaticRungWarm, rate: 1, target: 400},
		{name: "far media seek", origin: mediaRungWarm, rate: 1, target: 400},
		{name: "past the base limit without a sample", origin: clientRungWarm, target: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			close(done)
			proc := &fakeProc{done: done, kill: make(chan struct{})}
			warmed := &run{track: 1, seq: 7, startSeg: 3, maxDone: 4, produced: 2, proc: proc}
			warm := &adjacentRungWarm{
				track: 1, origin: tc.origin, segment: 3, through: 4,
				ctx: ctx, cancel: cancel, run: warmed, segmentsPerSecond: tc.rate,
			}
			foreground := &run{
				track: 0, startSeg: 3, maxDone: tc.target - 1, produced: tc.target - 3,
				proc: &fakeProc{done: done, kill: make(chan struct{})},
			}
			s := &Session{
				m:   &Manager{opts: options{restartAhead: 4 * time.Second}},
				log: slog.Default(), velaRungSwitch: true, adaptiveHLS: true, segDur: 2 * time.Second,
				sessionDelivery: sessionDelivery{changed: make(chan struct{})},
				sessionEncoding: sessionEncoding{cur: foreground, runSeq: 6},
				adjacentWarm:    warm,
			}
			defer s.watchers.Wait()

			attempted := false
			waiting, grace := s.adaptiveRungDemandLocked(1, tc.target, false, &attempted)
			if waiting || grace != 0 || !attempted || s.cur != foreground || s.adjacentWarm != nil || ctx.Err() == nil {
				t.Fatal("seek did not cancel the warm and fall through to foreground demand")
			}
			s.wantTrack = 1 // The segment handler selects the requested rung after warm demand falls through.
			if !s.needsRestartLocked(tc.target) {
				t.Fatalf("foreground demand did not restart at segment %d", tc.target)
			}
		})
	}
}
