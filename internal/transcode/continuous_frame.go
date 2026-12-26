package transcode

import (
	"bytes"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/hoststat"
)

// This budget is shared by all continuous pipelines. It accounts for optional
// queue slots at their full picture size, even when renditions share a picture.
// A short interleave allowance per socket and pictures actively in use remain
// outside the budget so consumers can always make progress.
//
// rawLookaheadBytes holds three kinds of charge: fixed queue depths
// (ReserveRawLookahead), guarantees (GuaranteeRawLookahead) and optional
// per-picture charges (TryRawLookahead). What they leave is the elastic pool
// that decoded-input queues share evenly per output (RawShare).
var rawLookaheadBytes atomic.Int64

// rawFixedBytes is the part of rawLookaheadBytes held by fixed depths and
// guarantees: buffers every running pipeline keeps for its whole life.
var rawFixedBytes atomic.Int64

// rawLookaheadFloor is the budget with no outputs that need more.
const rawLookaheadFloor = 384 << 20

var rawLimitLogged atomic.Int64

// LargePicture reports a picture over 1080p. One at 4K is 12.4 MB, so queues that
// hold seconds of smaller pictures hold far fewer of these.
func (f RawFormat) LargePicture() bool {
	return int64(f.Width)*int64(f.Height) > 1920*1088
}

// decoderLookahead is how many pictures wait before and after their sound joins
// them. A live source passes each one on at once. For large pictures the
// programme's own lookahead holds the rest.
func decoderLookahead(f RawFormat, live bool) (reading, assembled int) {
	reading, assembled = 8, 8
	if f.LargePicture() {
		reading, assembled = 4, 2
	}
	if live {
		assembled = 0
	}
	return reading, assembled
}

// encoderLookahead is how many pictures wait in each step of an encoder. They only
// even out scheduling, so a few are enough for large ones.
func encoderLookahead(f RawFormat) int {
	if f.LargePicture() {
		return 3
	}
	return 8
}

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
			rawFixedBytes.Add(reserved)
			return minimum + int(extra), sync.OnceFunc(func() {
				rawFixedBytes.Add(-reserved)
				ReleaseRawLookahead(reserved)
			})
		}
	}
}

// TryRawLookahead accounts for an optional picture in a nonblocking queue.
// ReleaseRawLookahead returns the same charge when it leaves that queue.
// The outputs' decoded-input allowances (RawShare) are reserved against it,
// so an optional charge never takes lookahead a decoder is entitled to.
func TryRawLookahead(size int64) bool {
	claimed := rawElasticClaim()
	if rawLookaheadBytes.Add(size)+claimed <= rawLookaheadLimit() {
		return true
	}
	ReleaseRawLookahead(size)
	return false
}

// GuaranteeRawLookahead charges memory that must always be available, such as
// the pictures an output's encoders may still be taking when its next tick
// is published. It is never refused: elastic decoded-input queues give way
// (their share shrinks and playout drains them), and fixed depths and
// optional charges see less room.
func GuaranteeRawLookahead(size int64) func() {
	if size <= 0 {
		return func() {}
	}
	rawFixedBytes.Add(size)
	rawLookaheadBytes.Add(size)
	return sync.OnceFunc(func() {
		rawFixedBytes.Add(-size)
		ReleaseRawLookahead(size)
	})
}

func ReleaseRawLookahead(size int64) {
	if size != 0 {
		rawLookaheadBytes.Add(-size)
	}
}

// rawLookaheadLimit scales with what the running outputs need: their fixed
// buffers plus one second of decoded pictures each at its own format
// (RawShare). With few or small outputs it stays at the floor, which a
// low-memory host still caps at a sixteenth of its optional memory; it only
// grows above that while outputs need it, and never past an eighth.
func rawLookaheadLimit() int64 {
	optional := hoststat.OptionalMemoryLimit()
	floor := min(rawLookaheadFloor, optional/16)
	needed := rawFixedBytes.Load() + rawShareSeconds.Load()
	limit := max(floor, min(optional/8, needed))
	if rawLimitLogged.Swap(limit) != limit {
		slog.Debug("raw lookahead limit changed", "limit", limit, "outputs", rawShareCount.Load(), "needed", needed, "fixed", rawFixedBytes.Load(), "floor", floor, "ceiling", optional/8)
	}
	return limit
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
