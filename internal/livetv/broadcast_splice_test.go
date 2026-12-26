package livetv

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

type rateLiveDecoder struct {
	*broadcastFakeDecoder
	start, ptsOrigin time.Time
	ratePercent      int
	requestCPU       func() bool
}

func (d *rateLiveDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	tick := d.format.FrameTime(d.tick)
	timer := time.NewTimer(time.Until(d.start.Add(tick * 100 / time.Duration(d.ratePercent))))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return transcode.RawFrame{}, ctx.Err()
	case <-timer.C:
	}
	frame, err := d.broadcastFakeDecoder.Next(ctx)
	frame.SourcePTS = d.start.Sub(d.ptsOrigin).Round(d.format.FrameTime(1)) + tick
	frame.SourcePTSValid = true
	return frame, err
}

func (d *rateLiveDecoder) RetrySlowLiveVideo() (bool, bool) {
	return d.requestCPU != nil && d.requestCPU(), false
}

func TestSteadyBroadcastKeepsCadenceThroughOneSlowHardwareSwap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		format := smallBroadcastFormat()
		format.FPSNum = 25
		plan := broadcastPlan{id: "live", programme: true}
		planner := &providerBroadcastPlanner{}
		b, err := newBroadcast(t.Context(), &broadcastFakeRunner{}, broadcastFakePlanner{plan: plan}, format)
		if err != nil {
			t.Fatal(err)
		}
		queue := newBroadcastFrameQueue(format.FPSNum)
		defer queue.close()
		defer b.close()
		b.renditions["test"] = &broadcastRendition{queue: queue, encoder: &broadcastFakeEncoder{}, cancel: func() {}}
		b.burstNoWait = true
		b.viewers = 1
		origin := b.origin
		makeDecoder := func(start time.Time, rate int, picture byte) *rateLiveDecoder {
			return &rateLiveDecoder{
				broadcastFakeDecoder: &broadcastFakeDecoder{format: format, value: picture, closed: make(chan struct{})},
				start:                start,
				ptsOrigin:            origin,
				ratePercent:          rate,
			}
		}
		var requested atomic.Bool
		var opens atomic.Int32
		hardware := makeDecoder(origin, 90, 80)
		hardware.requestCPU = func() bool { return requested.CompareAndSwap(false, true) }
		first, err := hardware.Next(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		life, cancel := context.WithCancel(b.ctx)
		decoder := &providerBroadcastDecoder{
			decoder:  &admissionDecoder{Decoder: hardware, first: &first},
			planner:  planner,
			sourceID: plan.id,
			life:     life,
			cancel:   cancel,
			frame:    format.FrameTime(1),
			ready:    func() {},
			inputHealth: func() UpstreamHealth {
				return UpstreamHealth{Kind: "ts", LiveSocket: true, ReserveDepth: time.Second, PaceAhead: 2 * time.Second}
			},
			reopen: func() (transcode.Decoder, error) {
				return nil, errors.New("slow video recovery reopened at the live edge")
			},
			reopenSlow: func(at time.Duration) (transcode.Decoder, error) {
				opens.Add(1)
				if !requested.Load() {
					return nil, errors.New("decoder reopened without a CPU request")
				}
				// Start with a future source tick even though no replacement
				// output has aired yet. Hardware must play up to the join.
				cpu := makeDecoder(time.Now().Add(200*time.Millisecond), 125, 100)
				cpu.ptsOrigin = cpu.start.Add(-at - 5*format.FrameTime(1))
				return cpu, nil
			},
		}
		input := newBroadcastInput(b.ctx, plan, decoder, nil, format)
		input.activateNow()
		b.current = input
		go input.run(plan)
		synctest.Wait()
		b.start()

		watch, stop := context.WithTimeout(t.Context(), 21*time.Second)
		defer stop()
		sawRepeat, sawCPU := false, false
		var lastPTS time.Duration
		for tick := int64(0); format.FrameTime(tick) < 20*time.Second; tick++ {
			frame, ok := queue.pop(watch)
			want := origin.Add(format.FrameTime(tick))
			if !ok || !frame.OutputTime.Equal(want) || !time.Now().Equal(want) {
				frame.ReleaseVideo()
				t.Fatalf("tick %d was due at %v, received at %v with output time %v", tick, want, time.Now(), frame.OutputTime)
			}
			picture, hasPTS, pts := frame.Video[0], frame.SourcePTSValid, frame.SourcePTS
			hasPCM := len(frame.PCM) == tickSamples(format, tick)*format.Channels*2 && frame.PCM[len(frame.PCM)-1] != 0
			frame.ReleaseVideo()
			if !hasPCM || (picture != 80 && picture != 100) {
				t.Fatalf("tick %d aired silence or left the programme", tick)
			}
			if sawCPU && (picture != 100 || !hasPTS) {
				t.Fatalf("tick %d lost the fast CPU decoder", tick)
			}
			if picture == 100 && !sawCPU && pts-lastPTS != format.FrameTime(1) {
				t.Fatalf("CPU splice skipped sound: previous source PTS %v, incoming %v", lastPTS, pts)
			}
			if hasPTS {
				lastPTS = pts
			}
			sawRepeat = sawRepeat || !hasPTS
			sawCPU = sawCPU || picture == 100
		}
		if !sawRepeat || !sawCPU || opens.Load() != 1 {
			t.Fatalf("repeated frames = %v, CPU aired = %v, decoder opens = %d", sawRepeat, sawCPU, opens.Load())
		}
	})
}

type changingLiveDecoder struct {
	picture bool
	once    bool
}

func (d *changingLiveDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	if d.picture {
		if d.once {
			d.picture = false
		}
		return transcode.RawFrame{Video: []byte{1}, SourcePTS: time.Second, SourcePTSValid: true}, nil
	}
	return transcode.RawFrame{}, transcode.ErrInputChanged
}

func (d *changingLiveDecoder) Close() error { return nil }

// Recovery stays inside the same output-facing decoder until distinct failed
// decoders prove the input cannot air. Neither duplicate observations nor old
// changes may turn an otherwise recoverable input into a storm.
func TestLiveChangeStormFailsOver(t *testing.T) {
	t0 := time.Unix(1000, 0)
	now := t0
	l := newSteadyLadder()
	p := &providerBroadcastPlanner{ladder: l, s: &Service{o: Options{Now: func() time.Time { return now }}}}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	first := &changingLiveDecoder{}
	d := &providerBroadcastDecoder{decoder: first, planner: p, sourceID: "primary", life: ctx, frame: time.Second / 30}
	defer d.Close()
	opens := 1
	d.reopen = func() (transcode.Decoder, error) {
		opens++
		now = t0.Add(time.Duration(opens-1) * 7 * time.Second)
		return &changingLiveDecoder{}, nil
	}
	sources := []string{"primary", "backup"}
	l.opened("primary", t0)
	_, err := d.Next(ctx)
	if !errors.Is(err, errSteadyChangeStorm) || opens != steadyChangeLimit {
		t.Fatalf("opens=%d error=%v, want three distinct failed decoders then change storm", opens, err)
	}
	if d.currentDecoder() != first || d.aired.Load() != 0 {
		t.Fatal("failed splices replaced the current decoder or reported playback")
	}
	at := l.failed("primary", err, false, false, sources, now)
	id, edge, ok, _ := l.choose(sources, at)
	if !at.Equal(now) || !ok || id != "backup" || edge {
		t.Fatalf("storm chose %q edge=%v ok=%v at=%v, want backup immediately", id, edge, ok, at)
	}
	// Even after the backup ends, the primary must remain parked.
	l.opened("backup", now)
	l.failed("backup", errors.New("backup ended"), false, true, sources, now.Add(time.Second))
	id, _, _, _ = l.choose(sources, now.Add(steadyParked-time.Second))
	if id == "primary" {
		t.Fatal("storm source retried during cooldown")
	}
	l.next = ""
	if id, _, ok, _ := l.choose(sources, now.Add(steadyParked)); !ok || id != "primary" {
		t.Fatal("storm source did not become eligible after the ordinary cooldown")
	}

	// Three widely separated changes, or changes separated by productive
	// playback, must not be classified as an unproductive twenty-second storm.
	for _, productive := range []bool{false, true} {
		ladder := newSteadyLadder()
		for i := range 3 {
			step := 11 * time.Second
			if productive {
				step = time.Second
			}
			if ladder.changed("input", productive, t0.Add(time.Duration(i)*step)) {
				t.Fatal("old or productive changes counted as a storm")
			}
		}
	}
	// One change with a good successor splices a picture through the same
	// wrapper, even before the first picture and without a starvation interface.
	p.ladder = newSteadyLadder()
	healed := &providerBroadcastDecoder{decoder: &changingLiveDecoder{}, planner: p, sourceID: "healed", life: ctx, frame: time.Second / 30, ready: func() {}}
	defer healed.Close()
	healed.reopen = func() (transcode.Decoder, error) { return &changingLiveDecoder{picture: true}, nil }
	healed.cur = startPump(ctx, healed.currentDecoder())
	oldPump := healed.cur
	frame, err := healed.Next(ctx)
	if err != nil || !frame.SourcePTSValid || !healed.passed {
		t.Fatalf("in-place recovery returned frame=%+v err=%v", frame, err)
	}
	// Seeing that same change again must not consume another storm slot.
	before := p.ladder.state("healed").changes
	firstStorm := healed.noteChange(oldPump)
	secondStorm := healed.noteChange(oldPump)
	if firstStorm || secondStorm || before != p.ladder.state("healed").changes {
		t.Fatal("duplicate change signature counted as a storm")
	}
}

// Only complete new pictures count, but they don't need to have reached the
// playout clock before a short-lived decoder is replaced.
func TestLiveChangeStormAllowsRepeatedProductiveSplices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		p := &providerBroadcastPlanner{ladder: newSteadyLadder(), s: &Service{o: Options{Now: time.Now}}}
		open := func() (transcode.Decoder, error) {
			return &changingLiveDecoder{picture: true, once: true}, nil
		}
		first, _ := open()
		d := &providerBroadcastDecoder{decoder: first, reopen: open, planner: p, sourceID: "primary",
			life: ctx, frame: time.Second / 30, ready: func() {}}
		defer d.Close()
		for i := range steadyChangeLimit + 1 {
			frame, err := d.Next(ctx)
			if err != nil || !frame.SourcePTSValid {
				t.Fatalf("picture %d: valid timestamp = %v, error = %v", i, frame.SourcePTSValid, err)
			}
			frame.ReleaseVideo()
		}
	})
}
