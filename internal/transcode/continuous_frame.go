package transcode

import (
	"bytes"
	"sync"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/hoststat"
)

// This budget is shared by all continuous pipelines. It accounts for optional
// queue slots at their full picture size, even when renditions share a picture.
// A short interleave allowance per socket and pictures actively in use remain
// outside the budget so consumers can always make progress.
var rawLookaheadBytes atomic.Int64

// ReserveRawLookahead returns a channel depth and a release function. Callers
// release the reservation only after producers stop and the channel is drained.
func ReserveRawLookahead(format RawFormat, minimum, preferred int) (int, func()) {
	size := int64(format.Width) * int64(format.Height) * 3 / 2
	if size <= 0 || minimum >= preferred {
		return preferred, func() {}
	}
	for {
		used := rawLookaheadBytes.Load()
		available := max(0, rawLookaheadLimit()-used)
		extra := min(int64(preferred-minimum), available/size)
		reserved := extra * size
		if rawLookaheadBytes.CompareAndSwap(used, used+reserved) {
			return minimum + int(extra), sync.OnceFunc(func() { ReleaseRawLookahead(reserved) })
		}
	}
}

// TryRawLookahead accounts for an optional picture in a nonblocking queue.
// ReleaseRawLookahead returns the same charge when it leaves that queue.
func TryRawLookahead(size int64) bool {
	if rawLookaheadBytes.Add(size) <= rawLookaheadLimit() {
		return true
	}
	ReleaseRawLookahead(size)
	return false
}

func ReleaseRawLookahead(size int64) {
	if size != 0 {
		rawLookaheadBytes.Add(-size)
	}
}

func rawLookaheadLimit() int64 {
	return min(384<<20, hoststat.OptionalMemoryLimit()/16)
}

// Keep enough returned pictures for bursty encoder handoffs. UHD pictures
// are nearly 12 MiB each, so a small global idle cap can turn ordinary return
// bursts across a few decoders into repeated allocations.
var rawIdleBytes atomic.Int64

type rawVideoPool struct {
	size   int
	mu     sync.Mutex
	idle   [4]*rawVideoBuffer
	count  int
	closed bool
}

type rawVideoBuffer struct {
	pool *rawVideoPool
	refs atomic.Int32
	data []byte
}

func (p *rawVideoPool) get() *rawVideoBuffer {
	p.mu.Lock()
	var b *rawVideoBuffer
	if p.count > 0 {
		p.count--
		b = p.idle[p.count]
		p.idle[p.count] = nil
		rawIdleBytes.Add(-int64(p.size))
	}
	p.mu.Unlock()
	if b == nil {
		b = &rawVideoBuffer{pool: p, data: make([]byte, p.size)}
	}
	b.refs.Store(1)
	return b
}

func (p *rawVideoPool) put(b *rawVideoBuffer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.count == len(p.idle) {
		return
	}
	size := int64(p.size)
	if rawIdleBytes.Add(size) > min(192<<20, hoststat.OptionalMemoryLimit()/32) {
		rawIdleBytes.Add(-size)
		return
	}
	p.idle[p.count] = b
	p.count++
}

func (p *rawVideoPool) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	rawIdleBytes.Add(-int64(p.count) * int64(p.size))
	clear(p.idle[:])
	p.count = 0
}

// RetainVideo returns another owned reference to this frame's picture.
// Audio and metadata are still shared. Release each owned reference once.
func (f RawFrame) RetainVideo() RawFrame {
	if f.videoBuffer != nil {
		f.videoBuffer.refs.Add(1)
	}
	return f
}

// ReleaseVideo gives up ownership of the picture and clears Video. It is safe
// on ordinary frames, which have no pooled storage.
func (f *RawFrame) ReleaseVideo() {
	b := f.videoBuffer
	f.Video, f.videoBuffer = nil, nil
	if b != nil && b.refs.Add(-1) == 0 {
		b.pool.put(b)
	}
}

// SetVideoFrom replaces the picture with its own reference to src's picture.
func (f *RawFrame) SetVideoFrom(src RawFrame) {
	src = src.RetainVideo()
	f.ReleaseVideo()
	f.Video, f.videoBuffer = src.Video, src.videoBuffer
}

// MakeVideoWritable detaches a picture that may still be shared. With force,
// it also copies ordinary frames, whose sharing is tracked by the caller.
func (f *RawFrame) MakeVideoWritable(force bool) {
	if force || f.videoBuffer != nil && f.videoBuffer.refs.Load() > 1 {
		video := bytes.Clone(f.Video)
		f.ReleaseVideo()
		f.Video = video
	}
}
