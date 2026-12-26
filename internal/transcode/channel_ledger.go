package transcode

import (
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/hoststat"
)

// Modelled processor cost in cores at 30 fps, relative to 1080p. The live
// chain's measured 2.0 cores split into decoding, scaling and raw transfer,
// which hardware encoding leaves on the processor, and the x264 encode itself.
const (
	channelInputCores    = 0.45
	channelSoftwareCores = 1.55
	channelHEVCFactor    = 2.5 // libx265 against libx264 at these settings
	channelUploadCores   = 0.10
	onDemandSteadyCores  = 2.0
	onDemandBurst        = 30 * time.Second // fills its buffer at full speed first
	parkedDecoderAfter   = 2 * time.Second
)

// unmeasuredCost discounts the model until this server is measured: the model
// comes from difficult pictures on an old processor.
const unmeasuredCost = 0.5

func channelScale(height, fpsNum, fpsDen int) float64 {
	fps := 30.0
	if fpsNum > 0 && fpsDen > 0 {
		fps = float64(fpsNum) / float64(fpsDen)
	}
	return float64(height*height) / (1080 * 1080) * fps / 30
}

func (w ChannelWork) cores(hardware bool) float64 {
	if hardware {
		return channelUploadCores * channelScale(max(w.WorkingHeight, w.Height), w.FPSNum, w.FPSDen)
	}
	cost := channelSoftwareCores * channelScale(w.Height, w.FPSNum, w.FPSDen)
	if w.Codec == "hevc" {
		cost *= channelHEVCFactor
	}
	return cost
}

// channelLedger counts the processor time of continuous outputs and of the
// encoding they must leave room for. Decoders, baseline renditions and
// on-demand encodes are always admitted; optional renditions only when they
// fit, and they are asked to yield when other work arrives.
type channelLedger struct {
	mu       sync.Mutex
	now      func() time.Time
	limit    func() hoststat.CPULimit
	cost     func() float64 // this server's cost against the model
	grants   map[*ChannelGrant]struct{}
	decoders map[*decoderCharge]struct{}
	onDemand map[*onDemandCharge]struct{}
}

type decoderCharge struct {
	cores    float64
	lastTake time.Time // when a picture was last taken, or the decoder started
}

type onDemandCharge struct {
	burst, steady float64
	started       time.Time
}

func newChannelLedger() *channelLedger {
	return &channelLedger{cost: func() float64 { return unmeasuredCost }, now: time.Now, limit: hoststat.CPUAllowance,
		grants: map[*ChannelGrant]struct{}{}, decoders: map[*decoderCharge]struct{}{}, onDemand: map[*onDemandCharge]struct{}{}}
}

// usageLocked counts running work. A rendition asked to yield still runs until
// it is released or replaced; only the choice of what else must yield may treat
// it as gone.
func (l *channelLedger) usageLocked(yielded bool) (channels, others float64) {
	now := l.now()
	for d := range l.decoders {
		// A prepared input waits with a full queue and costs nothing.
		if now.Sub(d.lastTake) < parkedDecoderAfter {
			channels += d.cores
		}
	}
	for g := range l.grants {
		if yielded || !g.yielding {
			channels += g.cores
		}
	}
	for o := range l.onDemand {
		if now.Sub(o.started) < onDemandBurst {
			others += o.burst
		} else {
			others += o.steady
		}
	}
	return channels, others
}

func (l *channelLedger) overLocked(extra, another float64, yielded bool) bool {
	limit := l.limit()
	channels, others := l.usageLocked(yielded)
	channels += extra
	return !limit.Complete || channels > limit.Cores*continuousHostShare || channels+others+another > limit.Cores
}

// optionalFitsLocked keeps the channel, with a programme change, inside Live
// TV's share, and room for one more ordinary channel on the whole server.
func (l *channelLedger) optionalFitsLocked(work ChannelWork, cores float64, hardware bool) bool {
	overlap := channelInputCores * l.cost() * channelScale(work.WorkingHeight, work.FPSNum, work.FPSDen)
	another := l.cost() * (2*channelInputCores + ChannelWork{Codec: "h264", Height: 720, WorkingHeight: 720}.cores(hardware))
	return !l.overLocked(cores+overlap, another, true)
}

// relieveLocked asks optional renditions to yield, the costliest first, until
// the rest fits.
func (l *channelLedger) relieveLocked() {
	for l.overLocked(0, 0, false) {
		var worst *ChannelGrant
		for g := range l.grants {
			if g.work.Kind == ChannelWorkOptional && !g.yielding && (worst == nil || g.cores > worst.cores) {
				worst = g
			}
		}
		if worst == nil {
			return
		}
		worst.yieldLocked()
	}
}

func (l *channelLedger) relieve() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.relieveLocked()
}

func (l *channelLedger) addDecoder(f RawFormat) *decoderCharge {
	l.mu.Lock()
	defer l.mu.Unlock()
	d := &decoderCharge{cores: l.cost() * channelInputCores * channelScale(f.Height, f.FPSNum, f.FPSDen), lastTake: l.now()}
	l.decoders[d] = struct{}{}
	l.relieveLocked()
	return d
}

func (l *channelLedger) decoderTook(d *decoderCharge) {
	l.mu.Lock()
	d.lastTake = l.now()
	l.mu.Unlock()
}

func (l *channelLedger) removeDecoder(d *decoderCharge) {
	l.mu.Lock()
	delete(l.decoders, d)
	l.mu.Unlock()
}

func (l *channelLedger) addOnDemand(c Command, threads int) func() {
	height := c.hardwareLoad.height
	if height <= 0 {
		height = 1080
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	steady := l.cost() * onDemandSteadyCores * channelScale(height, 30, 1)
	o := &onDemandCharge{steady: steady, burst: max(steady, float64(threads)), started: l.now()}
	l.onDemand[o] = struct{}{}
	l.relieveLocked()
	return sync.OnceFunc(func() {
		l.mu.Lock()
		delete(l.onDemand, o)
		l.mu.Unlock()
	})
}
