package livetv

import (
	"context"
	"sync"

	"github.com/braedonsaunders/ether/internal/transcode"
)

type broadcastQueuedFrame struct {
	frame  transcode.RawFrame
	charge int64
}

const broadcastPictureHandoff = 2

// Encoder scheduling must not stop the output clock or discard PCM. Reserve
// six seconds of ticks. Beyond a second of backlog, retain ten pictures per
// second while preserving every audio tick. Pictures keep advancing during a
// dip, and an element cut always carries its new picture on the exact tick.
// An encoder reporting below realtime enters pressure at a quarter second,
// before a fresh viewer's short opening window can run dry.
// Beyond six seconds, extra backlog retains PCM and cut pictures only.
type broadcastFrameQueue struct {
	mu         sync.Mutex
	frames     []broadcastQueuedFrame
	head       int
	fps        int
	tick       int64
	repeating  bool
	held       transcode.RawFrame
	closed     bool
	heldPolicy []any
	ready      chan struct{}
	// tolerance is the backlog (in ticks) the output's published lead can
	// absorb before pictures degrade; below fps it is ignored.
	tolerance int
}

func newBroadcastFrameQueue(fps int) *broadcastFrameQueue {
	return &broadcastFrameQueue{fps: fps, frames: make([]broadcastQueuedFrame, 0, fps*6), ready: make(chan struct{}, 1)}
}

func (q *broadcastFrameQueue) push(frame transcode.RawFrame, forcePicture, slowEncoder bool) (changed, repeating bool, pending int) {
	return q.pushReserved(frame, forcePicture, slowEncoder, 0)
}

// pushReserved takes ownership of a startup picture reservation, if present.
func (q *broadcastFrameQueue) pushReserved(frame transcode.RawFrame, forcePicture, slowEncoder bool, charge int64) (changed, repeating bool, pending int) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		transcode.ReleaseRawLookahead(charge)
		return false, false, 0
	}
	frame = frame.RetainVideo()
	pending = len(q.frames) - q.head
	was := q.repeating
	threshold, recovery := max(q.fps, q.tolerance), q.fps/4
	if slowEncoder {
		threshold, recovery = max(1, q.fps/4), max(1, q.fps/8)
	}
	if pending >= threshold {
		q.repeating = true
	} else if pending <= recovery {
		q.repeating = false
	}
	// Preserve the output clock, exact cut pictures and every audio tick.
	// Beyond the small handoff allowance, request room for each new picture.
	repeat := q.repeating && (q.tick%3 != 0 || pending >= q.fps*6)
	samePicture := len(frame.Video) > 0 && len(frame.Video) == len(q.held.Video) && &frame.Video[0] == &q.held.Video[0]
	if pending < broadcastPictureHandoff || forcePicture || repeat || samePicture {
		transcode.ReleaseRawLookahead(charge)
		charge = 0
	} else if charge == 0 && q.held.Video != nil {
		size := int64(len(frame.Video))
		if transcode.TryRawLookahead(size) {
			charge = size
		} else {
			repeat = true
			q.repeating = true
		}
	}
	if repeat && !forcePicture && q.held.Video != nil {
		frame.SetVideoFrom(q.held)
		frame.RepeatVideo = true
		frame.PolicyTags = mergeBroadcastTags(frame.PolicyTags, q.heldPolicy)
	} else {
		q.held.SetVideoFrom(frame)
		q.heldPolicy = frame.PolicyTags
	}
	q.tick++
	q.frames = append(q.frames, broadcastQueuedFrame{frame: frame, charge: charge})
	changed, repeating = was != q.repeating, q.repeating
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
	return
}

func (q *broadcastFrameQueue) pop(ctx context.Context) (transcode.RawFrame, bool) {
	for {
		if ctx.Err() != nil {
			return transcode.RawFrame{}, false
		}
		q.mu.Lock()
		if q.head < len(q.frames) {
			frame := q.frames[q.head]
			q.frames[q.head] = broadcastQueuedFrame{}
			transcode.ReleaseRawLookahead(frame.charge)
			q.head++
			if q.head == len(q.frames) {
				q.frames = q.frames[:0]
				q.head = 0
			} else if q.head >= q.fps*6 {
				n := copy(q.frames, q.frames[q.head:])
				clear(q.frames[n:])
				q.frames = q.frames[:n]
				q.head = 0
			}
			q.mu.Unlock()
			return frame.frame, true
		}
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return transcode.RawFrame{}, false
		case <-q.ready:
		}
	}
}

func (q *broadcastFrameQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.held.ReleaseVideo()
	q.heldPolicy = nil
	for i := q.head; i < len(q.frames); i++ {
		q.frames[i].frame.ReleaseVideo()
		transcode.ReleaseRawLookahead(q.frames[i].charge)
	}
	q.frames = nil
	q.head = 0
}

func mergeBroadcastTags(a, b []any) []any {
	out := append([]any(nil), a...)
	for _, tag := range b {
		found := false
		for _, old := range out {
			if old == tag {
				found = true
				break
			}
		}
		if !found {
			out = append(out, tag)
		}
	}
	return out
}

// setTolerance sets how many ticks of encoder backlog the published lead
// absorbs before the queue degrades pictures (see push).
func (q *broadcastFrameQueue) setTolerance(ticks int) {
	q.mu.Lock()
	q.tolerance = ticks
	q.mu.Unlock()
}
