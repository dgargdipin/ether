package transcode

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type encodeSpeedWaitSignal struct{ waiting bool }

func (s *encodeSpeedWaitSignal) EncoderInputWaitingForData() bool { return s.waiting }

type encodeSpeedFixture struct {
	s   *Session
	r   *run
	now time.Time
}

func newEncodeSpeedFixture(proto string) *encodeSpeedFixture {
	r := &run{
		started: time.Unix(1, 0),
		spec: runSpec{
			Protocol: proto,
			Info: core.MediaInfo{Streams: []core.StreamInfo{
				{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, FrameRate: 50},
			}},
			Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: 2160},
		},
	}
	r.trackEncodeSpeed(Command{Args: []string{"-c:v", "libx264"}})
	f := &encodeSpeedFixture{r: r, s: &Session{proto: proto, sessionEncoding: sessionEncoding{cur: r}}}
	f.s.m = &Manager{opts: options{now: func() time.Time { return f.now }}}
	if proto == core.ProtocolDASH {
		f.s.dash = &dashState{}
	}
	return f
}

func (f *encodeSpeedFixture) report(at, out time.Duration) {
	f.r.progressMu.Lock()
	f.r.progress = Progress{Updated: f.r.started.Add(at), OutTime: out, Frame: int64(out / (20 * time.Millisecond))}
	f.r.progressMu.Unlock()
}

func (f *encodeSpeedFixture) observe(at time.Duration) {
	f.now = f.r.started.Add(at)
	f.s.mu.Lock()
	f.s.observeEncodeSpeedLocked(f.r)
	f.s.mu.Unlock()
}

func (f *encodeSpeedFixture) sample(at, out time.Duration) {
	f.report(at, out)
	f.observe(at)
}

func (f *encodeSpeedFixture) routeSample() encodeSpeedSample {
	m := f.s.m
	if m.encodeSpeeds == nil {
		return encodeSpeedSample{}
	}
	sample, _ := m.encodeSpeeds.Get(m.encodeSpeedKey(f.r.spec, f.r.speedCommand, nil))
	return sample
}

func (f *encodeSpeedFixture) checkSpeeds(t *testing.T, route, ladder float64) {
	t.Helper()
	gotRoute, gotLadder := f.routeSample().speed, f.s.ladderSpeeds[f.r.track]
	if gotRoute != route || gotLadder != (ladderSpeedSample{admission: ladder, estimate: ladder}) {
		t.Fatalf("shared speed = %g, ladder sample = %+v, want %g and %g", gotRoute, gotLadder, route, ladder)
	}
}

func TestEncodeSpeedDropsSourceWaitWindow(t *testing.T) {
	const second = time.Second
	for _, proto := range []string{core.ProtocolHLS, core.ProtocolDASH} {
		t.Run(proto, func(t *testing.T) {
			f := newEncodeSpeedFixture(proto)
			source := &encodeSpeedWaitSignal{}
			f.r.inputWait = source
			f.sample(2*second, 2*second)
			f.sample(4*second, 5*second)
			f.sample(6*second, 6*second)
			f.checkSpeeds(t, 1.5, 1.5)
			previous := f.routeSample()
			if sample := f.r.speedSampler; sample.slow != 1 || sample.ladderSlow != 1 {
				t.Fatalf("expected one slow window before source wait, got %+v", sample)
			}
			if f.s.isDASH() {
				f.s.dash.mpd = []byte("cached")
			}

			// The monitor sees a source wait between FFmpeg reports. The next
			// report spans that gap and arrives before the recovery observation.
			source.waiting = true
			f.observe(7 * second)
			if sample := f.r.speedSampler; sample != (encodeSpeedSampler{}) {
				t.Fatalf("source wait with no fresh progress left sampler state: %+v", sample)
			}
			source.waiting = false
			f.report(8*second, 6500*time.Millisecond)
			f.observe(9 * second)
			f.observe(9500 * time.Millisecond)
			if !f.r.speedSampler.baseline.Updated.IsZero() {
				t.Fatal("progress from before recovery was reused as a baseline")
			}
			f.sample(10*second, 7500*time.Millisecond)
			f.checkSpeeds(t, 1.5, 1.5)
			if got := f.routeSample(); got != previous {
				t.Fatalf("source wait changed the shared route sample: got %+v, want %+v", got, previous)
			}
			if f.s.isDASH() && f.s.dash.mpd == nil {
				t.Fatal("source wait invalidated the DASH manifest")
			}

			f.sample(12*second, 11500*time.Millisecond)
			f.checkSpeeds(t, 2, 2)
		})
	}
}

func TestEncodeSpeedStillMeasuresSlowEncoder(t *testing.T) {
	const second = time.Second
	for _, proto := range []string{core.ProtocolHLS, core.ProtocolDASH} {
		t.Run(proto, func(t *testing.T) {
			f := newEncodeSpeedFixture(proto)
			f.r.inputWait = &encodeSpeedWaitSignal{}
			f.sample(2*second, 2*second)
			f.sample(4*second, 4600*time.Millisecond)
			f.checkSpeeds(t, 1.3, 1.3)
			f.sample(6*second, 6800*time.Millisecond)
			f.checkSpeeds(t, 1.1, 1.1)
			f.sample(8*second, 8700*time.Millisecond)
			f.checkSpeeds(t, 1.1, 1.1)
			if sample := f.r.speedSampler; sample.slow != 0 || sample.ladderSlow != 1 {
				t.Fatalf("0.95x should count only toward ladder withdrawal, got %+v", sample)
			}
			if f.s.isDASH() {
				f.s.dash.mpd = []byte("cached")
			}
			f.sample(10*second, 10300*time.Millisecond)
			f.checkSpeeds(t, 1.1, 0.8)
			if f.s.isDASH() && f.s.dash.mpd != nil {
				t.Fatal("confirmed slow encoder did not invalidate the DASH manifest")
			}
			f.sample(12*second, 11900*time.Millisecond)
			f.checkSpeeds(t, 0.8, 0.8)
		})
	}
}

func TestEncodeSpeedWindowLimits(t *testing.T) {
	const second = time.Second
	t.Run("startup and minimum window", func(t *testing.T) {
		f := newEncodeSpeedFixture(core.ProtocolHLS)
		f.sample(second, second)
		if !f.r.speedSampler.baseline.Updated.IsZero() {
			t.Fatal("startup progress was used as a baseline")
		}
		f.sample(2*second, 2*second)
		f.sample(3*second, 4*second)
		f.checkSpeeds(t, 0, 0)
		f.sample(4*second, 5*second)
		f.checkSpeeds(t, 1.5, 1.5)
	})
	t.Run("maximum window", func(t *testing.T) {
		f := newEncodeSpeedFixture(core.ProtocolHLS)
		f.sample(2*second, 2*second)
		f.sample(9*second, 16*second)
		f.checkSpeeds(t, 0, 0)
		f.sample(11*second, 19*second)
		f.checkSpeeds(t, 1.5, 1.5)
	})
	t.Run("stale progress", func(t *testing.T) {
		f := newEncodeSpeedFixture(core.ProtocolHLS)
		f.sample(2*second, 2*second)
		f.report(4*second, 6*second)
		f.observe(9 * second)
		f.checkSpeeds(t, 0, 0)
		if sample := f.r.speedSampler; sample != (encodeSpeedSampler{}) {
			t.Fatalf("stale progress left sampler state: %+v", sample)
		}
	})
}
