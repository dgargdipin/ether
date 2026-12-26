package transcode

import (
	"context"
	"errors"
	"time"
)

// ErrNoChannelCapacity refuses optional channel work. It is never returned for
// ChannelWorkBaseline.
var ErrNoChannelCapacity = errors.New("transcode: no spare capacity for an optional channel picture")

// ChannelWorkKind says whether work must run or may be given up.
type ChannelWorkKind uint8

const (
	// ChannelWorkBaseline is what a channel always gets. It is always granted
	// and counted; the encoder limit still applies when the encoder starts.
	ChannelWorkBaseline ChannelWorkKind = iota
	// ChannelWorkOptional improves on the baseline. It is granted only when it
	// fits, and is asked to yield when other work needs the room.
	ChannelWorkOptional
)

// ChannelWork describes one rendition encoder.
type ChannelWork struct {
	Kind          ChannelWorkKind
	Codec         string // "h264" or "hevc"
	Height        int
	WorkingHeight int // picture received from the channel's clock
	FPSNum        int
	FPSDen        int
}

// ChannelGrant is one rendition encoder's reservation. Pass it in
// EncoderRequest.Grant: the encoder's slot then belongs to the grant, so it
// survives an exchange of encoders, and the grant is re-priced if the encoder
// falls back to the processor.
type ChannelGrant struct {
	m *Manager

	// Guarded by the ledger.
	work     ChannelWork
	hardware bool
	cores    float64
	yielding bool
	yield    chan struct{}
	released bool

	// Guarded by the manager.
	slot      *transcodeSlot
	slotDone  func() // releases slot and what was taken with it
	extra     bool
	conceding bool // its encoder was asked to stop for playback
	concede   chan struct{}
}

// Yielded is closed when optional work must be given up. The holder either
// calls Replace with baseline work or stops its encoder and calls Release. Read
// it again after every Replace.
func (g *ChannelGrant) Yielded() <-chan struct{} {
	if g.m == nil {
		return nil
	}
	l := g.m.channels
	l.mu.Lock()
	defer l.mu.Unlock()
	return g.yield
}

func (g *ChannelGrant) yieldLocked() {
	if !g.yielding {
		g.yielding = true
		close(g.yield)
	}
}

// SetExtra marks an encoder whose viewers another running rendition can take
// over without a change of size. Only such an encoder gives its slot to playback.
func (g *ChannelGrant) SetExtra(extra bool) {
	if g.m == nil {
		return
	}
	g.m.mu.Lock()
	if extra && !g.extra {
		g.m.notifySlotsLocked() // playback may be waiting for one
	}
	g.extra = extra
	if !extra && g.conceding {
		// Its viewers lost the encoder they were to go to.
		g.conceding, g.concede = false, make(chan struct{})
	}
	g.m.mu.Unlock()
}

// Conceded is closed when playback needs this extra encoder's slot. The holder
// moves its viewers, stops the encoder and calls Release, or calls SetExtra(false)
// if they can no longer move. Read it again after every SetExtra.
func (g *ChannelGrant) Conceded() <-chan struct{} {
	if g.m == nil {
		return nil
	}
	g.m.mu.Lock()
	defer g.m.mu.Unlock()
	return g.concede
}

// Release returns the reservation. Call it once the encoder has exited; later
// calls do nothing.
func (g *ChannelGrant) Release() {
	if g == nil || g.m == nil {
		return
	}
	l := g.m.channels
	l.mu.Lock()
	done := g.released
	g.released = true
	delete(l.grants, g)
	l.mu.Unlock()
	if done {
		return
	}
	g.m.mu.Lock()
	release := g.slotDone
	g.slotDone = nil
	g.m.mu.Unlock()
	if release != nil {
		release()
	}
}

// Replace re-prices the grant for another rendition while its slot stays
// taken, so a full host can exchange one encoder for another. The old encoder
// must have exited. Baseline work always succeeds. Optional work never waits
// and never displaces anything; when refused, the previous reservation stands.
func (g *ChannelGrant) Replace(work ChannelWork) error {
	if g.m == nil {
		return nil
	}
	l := g.m.channels
	hardware := g.m.channelEncoderHardware(work.Codec)
	l.mu.Lock()
	defer l.mu.Unlock()
	if g.released {
		return errors.New("transcode: the channel reservation was released")
	}
	cores := l.cost() * work.cores(hardware)
	if work.Kind == ChannelWorkOptional {
		if !l.optionalFitsLocked(work, cores-g.cores, hardware) {
			return ErrNoChannelCapacity
		}
	}
	g.work, g.hardware, g.cores = work, hardware, cores
	if g.yielding {
		g.yielding, g.yield = false, make(chan struct{})
	}
	l.relieveLocked()
	return nil
}

// setRoute re-prices a grant whose encoder now runs on another route.
func (g *ChannelGrant) setRoute(hardware bool) {
	if g == nil {
		return
	}
	l := g.m.channels
	l.mu.Lock()
	defer l.mu.Unlock()
	if g.released || g.hardware == hardware {
		return
	}
	g.hardware, g.cores = hardware, l.cost()*g.work.cores(hardware)
	l.relieveLocked()
}

func (m *Manager) channelEncoderHardware(codec string) bool {
	_, hardware := videoEncoder(codec, m.HWAccel(), features{})
	return hardware
}

// ReserveChannelWork reserves one rendition encoder without waiting. The
// encoder limit is applied when the encoder starts.
func (m *Manager) ReserveChannelWork(work ChannelWork) (*ChannelGrant, error) {
	hardware := m.channelEncoderHardware(work.Codec)
	l := m.channels
	l.mu.Lock()
	defer l.mu.Unlock()
	g := &ChannelGrant{m: m, work: work, hardware: hardware, cores: l.cost() * work.cores(hardware), yield: make(chan struct{}), concede: make(chan struct{})}
	if work.Kind == ChannelWorkOptional && !l.optionalFitsLocked(work, g.cores, hardware) {
		return nil, ErrNoChannelCapacity
	}
	l.grants[g] = struct{}{}
	l.relieveLocked()
	if work.Kind == ChannelWorkOptional {
		m.channelWatch.Do(func() { go m.watchChannelGrants() })
	}
	return g, nil
}

// watchChannelGrants re-checks optional grants against limits that change by
// themselves: the processor allowance and prepared inputs coming on air.
func (m *Manager) watchChannelGrants() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
			m.channels.relieve()
		}
	}
}

// concedeChannelSlotLocked stops one encoder whose viewers another can take over,
// for playback waiting at the limit. The slot is free only once that encoder has
// exited, so the limit counts real encoders throughout.
func (m *Manager) concedeChannelSlotLocked() {
	l := m.channels
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var extra *ChannelGrant
	for g := range l.grants {
		if g.slot == nil || g.slot.released {
			continue
		}
		if g.conceding {
			return // one is already on its way
		}
		if g.extra {
			extra = g
		}
	}
	if extra != nil {
		extra.conceding = true
		close(extra.concede)
	}
}

// acquireChannelSlot takes an encoder's viewer slot, or keeps the one its grant
// already holds. A grant's slot is returned by Release, not by the encoder.
func (m *Manager) acquireChannelSlot(ctx context.Context, r EncoderRequest) (context.Context, *transcodeSlot, func(), error) {
	g := r.Grant
	if g != nil {
		m.mu.Lock()
		slot := g.slot
		held := slot != nil && !slot.released
		m.mu.Unlock()
		if held {
			return ctx, slot, func() {}, nil
		}
	}
	var slot *transcodeSlot
	var release func()
	var err error
	if r.KeepOneFree {
		ctx, slot, release, err = m.acquireSpareSlot(ctx, r.ClientCaps.MultiviewGroup)
	} else {
		ctx, slot, release, err = m.acquirePrioritySlotForGroup(ctx, SlotViewer, false, r.ClientCaps.MultiviewGroup)
	}
	if err != nil || g == nil {
		return ctx, slot, release, err
	}
	m.mu.Lock()
	// A slot that playback took still owes what was acquired with it.
	previous := g.slotDone
	g.slot, g.slotDone = slot, release
	m.mu.Unlock()
	if previous != nil {
		previous()
	}
	return ctx, slot, func() {}, nil
}

// chargeChannelEncoder counts an encoder that was started without a grant. Its
// slot stays with the encoder.
func (m *Manager) chargeChannelEncoder(r EncoderRequest) *ChannelGrant {
	_, height := outputSize(r.Source.Width, r.Source.Height, r.Decision.MaxHeight)
	g, _ := m.ReserveChannelWork(ChannelWork{Kind: ChannelWorkBaseline, Codec: r.Decision.VideoCodec, Height: height,
		WorkingHeight: r.Source.Height, FPSNum: r.Source.FPSNum, FPSDen: r.Source.FPSDen})
	return g
}
