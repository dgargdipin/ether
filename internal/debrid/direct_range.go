package debrid

import (
	"context"
	"math"

	"github.com/braedonsaunders/ether/internal/core"
)

type directRangeKey struct{}

type directTailKey struct{}

const directPlaybackHeadroom = 1.5

// A direct HTTP response owns one group of runs at a time. Keep their
// flights until consumed so a fast later run cannot evict its own bytes
// before the ordered response reaches them, even with disk caching off.
type directRange struct {
	end, groupEnd int64
	flights       map[int64]*blockFlight
}

func (s *httpSource) WithDirectRange(ctx context.Context, offset, length int64) (context.Context, func()) {
	f := s.f
	if length <= 2<<20 || offset < 0 || offset >= f.size || f.isRateLimited() {
		return ctx, func() {}
	}
	if p, _ := f.payload(); p.PluginStream {
		return ctx, func() {}
	}
	end := offset + min(length, f.size-offset)
	f.e.directRanges.Add(1)
	return context.WithValue(ctx, directRangeKey{}, &directRange{
		end: (end-1)/f.e.block + 1,
	}), func() { f.e.directRanges.Add(-1) }
}

// directCapacity uses the existing per-connection sample and the full
// provider budget. Queueing behind another viewer is excluded from the sample.
func (f *remoteFile) directCapacity() (limit int, perConnection float64, bitrate int64) {
	_, configured, _ := f.e.tuning()
	p, _ := f.payload()
	hostCap, _ := f.e.limit.current(dialAddr(p.URL))
	f.bmu.Lock()
	perConnection = f.tput
	f.bmu.Unlock()
	return min(configured, cap(f.conns), hostCap), perConnection, f.bitrateFloor.Load()
}

// DirectPlaybackCapacity reports the measured ceiling in bytes per second
// for selecting a release on a later play.
func (s *httpSource) DirectPlaybackCapacity() float64 {
	if p, _ := s.f.payload(); p.PluginStream {
		return 0
	}
	limit, perConnection, _ := s.f.directCapacity()
	return float64(limit) * perConnection
}

func (r *directRange) fill(f *remoteFile, ctx context.Context, first, maxRun int64) {
	if first < r.groupEnd || first >= r.end {
		return
	}
	limit, rate, bitrate := f.directCapacity()
	// A live response gets a share of the budget at each refill. The
	// admission gate still prioritizes a new viewer's head if earlier
	// responses started before it arrived and are using the spare slots.
	viewers := max(1, int(f.e.directRanges.Load()))
	lanes := int64(max(1, limit/viewers))
	if rate > 0 && bitrate > 0 {
		lanes = int64(math.Ceil(min(float64(lanes), directPlaybackHeadroom*float64(bitrate)/rate)))
	}
	windowRun := f.e.spanLimit(maxRun)
	window := max(1, int64(maxReadAheadBytes)/f.e.block)
	group := min(r.end-first, window, lanes*min(windowRun, window))
	stride := (group + lanes - 1) / lanes
	r.groupEnd = first + group
	r.flights = make(map[int64]*blockFlight)
	for lo := first; lo < r.groupEnd; lo += stride {
		hi := min(lo+stride, r.groupEnd)
		runCtx := ctx
		if lo != first {
			runCtx = context.WithValue(runCtx, directTailKey{}, true)
		}
		for idx := lo; idx < hi; idx++ {
			f.bmu.Lock()
			fl := f.flights[idx]
			present := f.presentLocked(idx)
			f.bmu.Unlock()
			if fl != nil {
				r.flights[idx] = fl
			}
			if !present {
				if hi-idx > maxRun {
					runCtx = context.WithValue(runCtx, spanFallbackKey{}, maxRun)
				}
				f.startRunRecording(runCtx, idx, hi-idx, fetchUrgent, false, r.flights)
				break
			}
		}
	}
}

// PrefetchPlaybackRange warms only the open representation at the playhead.
// It shares the file's background admission and never acquires a new link.
func (s *httpSource) PrefetchPlaybackRange(ctx context.Context, offset, length int64) error {
	f := s.f
	if f.e.passThrough() || offset < 0 || length <= 0 || offset >= f.size {
		return core.ErrNotAvailable
	}
	end := offset + min(length, f.size-offset)
	maxRun, _, _ := f.e.tuning()
	maxRun = min(maxRun, max(1, int64(defaultMaxRunBytes)/f.e.block))
	for idx := offset / f.e.block; idx*f.e.block < end; idx++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.diskHas(ctx, idx) {
			continue
		}
		blocks := (end-1)/f.e.block - idx + 1
		data, err := f.block(ctx, idx, fetchPrefetch, min(maxRun, blocks), ctx, nil)
		if err != nil {
			return err
		}
		if !f.diskHas(ctx, idx) {
			// A previously cached foreground block may exist only in memory.
			f.diskPut(idx, data)
			if !f.diskHas(ctx, idx) {
				return core.ErrNotAvailable
			}
		}
	}
	return ctx.Err()
}
