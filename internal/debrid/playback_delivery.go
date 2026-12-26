package debrid

import (
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// playbackDelivery measures the union of active range requests. Concurrent
// ranges contribute their bytes to the same interval, while cache hits and
// time between requests contribute nothing.
type playbackDelivery struct {
	mu            sync.Mutex
	bytes, blocks int64
	inFlight      int
	busy          time.Duration
	since         time.Time
}

func (d *playbackDelivery) begin(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inFlight == 0 {
		d.since = now
	}
	d.inFlight++
}

func (d *playbackDelivery) end(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.inFlight--
	if d.inFlight == 0 {
		d.busy += now.Sub(d.since)
	}
}

func (d *playbackDelivery) received(bytes int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.bytes += bytes
	d.blocks++
}

func (d *playbackDelivery) snapshot(now time.Time) core.SourceDelivery {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := core.SourceDelivery{
		Bytes: d.bytes, Fetches: d.blocks, Busy: d.busy, InFlight: d.inFlight,
	}
	if d.inFlight > 0 {
		s.Busy += now.Sub(d.since)
	}
	return s
}

func (s *httpSource) SourceDelivery() core.SourceDelivery {
	return s.f.delivery.snapshot(s.f.e.now())
}

var _ core.SourceDeliveryReporter = (*httpSource)(nil)
