package transcode

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
)

func ledgerManager(cores float64) (*Manager, *channelLedger, *time.Time) {
	now := time.Unix(1000, 0)
	l := newChannelLedger()
	l.cost = func() float64 { return 1 }
	l.now = func() time.Time { return now }
	l.limit = func() hoststat.CPULimit { return hoststat.CPULimit{Cores: cores, Complete: true} }
	m := &Manager{channels: l, stop: make(chan struct{})}
	m.state.Store(emptyHardwareState)
	m.channelWatch.Do(func() {}) // tests call relieve themselves
	return m, l, &now
}

var (
	optional1080 = ChannelWork{Kind: ChannelWorkOptional, Codec: "h264", Height: 1080, WorkingHeight: 1080, FPSNum: 30, FPSDen: 1}
	baseline720  = ChannelWork{Kind: ChannelWorkBaseline, Codec: "h264", Height: 720, WorkingHeight: 1080, FPSNum: 30, FPSDen: 1}
	raw1080      = RawFormat{Width: 1920, Height: 1080, FPSNum: 30, FPSDen: 1}
)

func yielded(g *ChannelGrant) bool {
	select {
	case <-g.Yielded():
		return true
	default:
		return false
	}
}

func TestOptionalChannelWorkNeedsRoom(t *testing.T) {
	for _, tc := range []struct {
		cores float64
		want  bool
	}{{2, false}, {4, false}, {6, true}, {8, true}, {16, true}} {
		m, l, _ := ledgerManager(tc.cores)
		l.addDecoder(raw1080)
		g, err := m.ReserveChannelWork(optional1080)
		if got := err == nil; got != tc.want || err != nil && !errors.Is(err, ErrNoChannelCapacity) {
			t.Errorf("%v cores: granted=%v err=%v, want %v", tc.cores, got, err, tc.want)
		}
		g.Release()
		if _, err := m.ReserveChannelWork(baseline720); err != nil {
			t.Errorf("%v cores: baseline refused: %v", tc.cores, err)
		}
	}
	m, l, _ := ledgerManager(64)
	l.limit = func() hoststat.CPULimit { return hoststat.CPULimit{Cores: 64} }
	if _, err := m.ReserveChannelWork(optional1080); !errors.Is(err, ErrNoChannelCapacity) {
		t.Fatalf("incomplete processor limit: %v", err)
	}
}

// Many channels asking at once can never together pass the limit.
func TestOptionalChannelWorkIsReservedAtomically(t *testing.T) {
	m, l, _ := ledgerManager(16)
	var wg sync.WaitGroup
	var mu sync.Mutex
	granted := 0
	for range 50 {
		wg.Go(func() {
			if _, err := m.ReserveChannelWork(optional1080); err == nil {
				mu.Lock()
				granted++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	l.mu.Lock()
	over := l.overLocked(0, 0, true)
	l.mu.Unlock()
	if granted == 0 || granted == 50 || over {
		t.Fatalf("granted %d of 50, over the limit: %v", granted, over)
	}
}

func TestOnDemandEncodeMakesOptionalWorkYield(t *testing.T) {
	m, l, now := ledgerManager(8)
	l.addDecoder(raw1080)
	g, err := m.ReserveChannelWork(optional1080)
	if err != nil {
		t.Fatal(err)
	}
	first := l.addOnDemand(Command{hardwareLoad: hardwareLoad{width: 1920, height: 1080}}, 4)
	if yielded(g) {
		t.Fatal("yielded while both fit")
	}
	second := l.addOnDemand(Command{hardwareLoad: hardwareLoad{width: 1920, height: 1080}}, 4)
	if !yielded(g) {
		t.Fatal("optional picture kept its processor time from playback")
	}
	if err := g.Replace(optional1080); !errors.Is(err, ErrNoChannelCapacity) || !yielded(g) {
		t.Fatalf("returned while playback needs the room: %v", err)
	}
	if err := g.Replace(baseline720); err != nil || yielded(g) {
		t.Fatalf("baseline exchange: %v, yielded=%v", err, yielded(g))
	}
	first()
	second()
	second() // releasing twice is harmless
	*now = now.Add(time.Minute)
	if err := g.Replace(optional1080); err != nil {
		t.Fatalf("return after playback: %v", err)
	}
	g.Release()
	g.Release()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.grants) != 0 || len(l.onDemand) != 0 {
		t.Fatalf("charges left: %d grants, %d on-demand", len(l.grants), len(l.onDemand))
	}
}

func TestHardwareFallbackIsRepriced(t *testing.T) {
	m, l, _ := ledgerManager(4)
	st := *emptyHardwareState
	st.hw = core.HWAccel{Name: AccelNVENC, Encoders: []string{"h264_nvenc"}}
	m.state.Store(&st)
	g, err := m.ReserveChannelWork(optional1080)
	if err != nil {
		t.Fatalf("hardware picture refused: %v", err)
	}
	l.addDecoder(raw1080)
	l.addDecoder(raw1080) // a programme change
	if yielded(g) {
		t.Fatal("a hardware picture yielded during a programme change")
	}
	g.setRoute(false)
	if !yielded(g) {
		t.Fatal("a processor fallback kept its hardware price")
	}
}

func TestParkedDecoderAndLowerLimit(t *testing.T) {
	m, l, now := ledgerManager(8)
	d := l.addDecoder(raw1080)
	*now = now.Add(time.Minute)
	l.mu.Lock()
	parked, _ := l.usageLocked(true)
	l.mu.Unlock()
	l.decoderTook(d)
	l.mu.Lock()
	airing, _ := l.usageLocked(true)
	l.mu.Unlock()
	if parked != 0 || airing != channelInputCores {
		t.Fatalf("parked %v, airing %v", parked, airing)
	}
	g, err := m.ReserveChannelWork(optional1080)
	if err != nil {
		t.Fatal(err)
	}
	l.limit = func() hoststat.CPULimit { return hoststat.CPULimit{Cores: 2, Complete: true} }
	l.relieve()
	if !yielded(g) {
		t.Fatal("kept an optional picture after the processor limit dropped")
	}
}

func TestPlaybackTakesOnlyAnExtraChannelSlot(t *testing.T) {
	m, _, _ := ledgerManager(16)
	m.cfg.MaxTranscodes = 1
	g, err := m.ReserveChannelWork(optional1080)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.acquireChannelSlot(context.Background(), EncoderRequest{Grant: g}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.acquirePrioritySlot(context.Background(), SlotViewer, false); err == nil || yielded(g) {
		t.Fatalf("took the slot a baseline rendition would hold: err=%v", err)
	}
	// Playback that can wait gets it once the encoder has exited, not before.
	got := make(chan func(), 1)
	go func() {
		_, release, err := m.acquirePrioritySlot(context.Background(), SlotViewer, true)
		if err != nil {
			t.Error(err)
		}
		got <- release
	}()
	g.SetExtra(true)
	<-g.Conceded()
	select {
	case <-got:
		t.Fatal("playback started beside the encoder it replaces")
	case <-time.After(20 * time.Millisecond):
	}
	g.Release()
	release := <-got
	m.mu.Lock()
	inUse := m.downloadEncodes
	m.mu.Unlock()
	if inUse != 1 {
		t.Fatalf("%d slots in use after the exchange, want playback's 1", inUse)
	}
	release()
}

func TestYieldedWorkIsChargedUntilItStops(t *testing.T) {
	m, l, _ := ledgerManager(16)
	g, err := m.ReserveChannelWork(optional1080)
	if err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	g.yieldLocked()
	running, _ := l.usageLocked(true)
	l.mu.Unlock()
	if running != g.cores {
		t.Fatalf("a yielding encoder counts %v cores, want %v until it stops", running, g.cores)
	}
	g.Release()
	l.mu.Lock()
	defer l.mu.Unlock()
	if after, _ := l.usageLocked(true); after != 0 {
		t.Fatalf("%v cores left after release", after)
	}
}

// An encoder that lost its slot and takes another must return everything it
// acquired with the first one.
func TestRetakenChannelSlotReleasesTheFirst(t *testing.T) {
	m, _, _ := ledgerManager(16)
	before := calibrationHolds()
	g, err := m.ReserveChannelWork(optional1080)
	if err != nil {
		t.Fatal(err)
	}
	take := func() {
		t.Helper()
		if _, _, _, err := m.acquireChannelSlot(context.Background(), EncoderRequest{Grant: g}); err != nil {
			t.Fatal(err)
		}
	}
	take()
	m.mu.Lock()
	m.releaseSlotLocked(g.slot)
	m.mu.Unlock()
	take()
	g.Release()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.downloadEncodes != 0 || len(m.slotHolders) != 0 || calibrationHolds() != before {
		t.Fatalf("left behind: %d slots, %d holders, %d calibration holds", m.downloadEncodes, len(m.slotHolders), calibrationHolds()-before)
	}
}

func calibrationHolds() int {
	vaapiCalibration.mu.Lock()
	defer vaapiCalibration.mu.Unlock()
	return vaapiCalibration.active
}
