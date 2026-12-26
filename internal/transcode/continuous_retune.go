package transcode

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// ErrRetuneSuperseded reports that a newer request replaced this one before it
// was applied.
var ErrRetuneSuperseded = errors.New("transcode: a newer picture change replaced this one")

// RetuneStep is how hard an encoder works on its picture. The picture itself,
// its size, frame rate and codec, and the sound stay as the encoder started.
type RetuneStep struct {
	BitrateKbps int
	Faster      bool // trade quality for speed when the processor encodes
	Work        ChannelWork
}

// RetuneResult reports the first segment made at the new step.
type RetuneResult struct {
	Seq int64
	Err error
}

type continuousRetune struct {
	to, from RetuneStep
	done     chan RetuneResult
}

type continuousRetunes struct {
	mu      sync.Mutex
	pending *continuousRetune
	ended   error
}

// Retune changes a running encoder's bitrate and speed at its next segment boundary,
// under the reservation it already holds. The old ffmpeg exits before the
// reservation is re-priced, so no moment needs a second encoder. When the new
// step is refused or cannot start, the encoder goes on at from; when that fails
// too, the encoder ends and Write reports why.
func (e *continuousEncoder) Retune(to, from RetuneStep) <-chan RetuneResult {
	r := &continuousRetune{to: to, from: from, done: make(chan RetuneResult, 1)}
	q := &e.retunes
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ended != nil {
		r.done <- RetuneResult{Err: q.ended}
		return r.done
	}
	if q.pending != nil {
		q.pending.done <- RetuneResult{Err: ErrRetuneSuperseded}
	}
	q.pending = r
	return r.done
}

func (q *continuousRetunes) take() *continuousRetune {
	q.mu.Lock()
	defer q.mu.Unlock()
	r := q.pending
	q.pending = nil
	return r
}

func (q *continuousRetunes) end() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ended = io.ErrClosedPipe
	if q.pending != nil {
		q.pending.done <- RetuneResult{Err: q.ended}
		q.pending = nil
	}
}

func (e *continuousEncoder) applyStep(s RetuneStep) {
	// Field by field: other goroutines read the decision's audio settings.
	e.req.Decision.BitrateKbps = s.BitrateKbps
	e.req.faster = s.Faster
	e.speed.Store(0)
}

// exchange runs on the encoder scheduler after the previous child has exited.
func (e *continuousEncoder) exchange(r *continuousRetune, seq, tick, mediaTick int64) (*continuousChild, error) {
	var reservation stepReservation = unreserved{}
	if e.req.Grant != nil {
		reservation = e.req.Grant
	}
	return exchangeStep(r, seq, reservation, func(s RetuneStep) (*continuousChild, error) {
		e.applyStep(s)
		return e.startGeneration(seq, tick, mediaTick)
	})
}

type stepReservation interface{ Replace(ChannelWork) error }

type unreserved struct{}

func (unreserved) Replace(ChannelWork) error { return nil }

func exchangeStep[C any](r *continuousRetune, seq int64, reservation stepReservation, start func(RetuneStep) (C, error)) (C, error) {
	err := reservation.Replace(r.to.Work)
	replaced := err == nil
	if replaced {
		var child C
		if child, err = start(r.to); err == nil {
			r.done <- RetuneResult{Seq: seq}
			return child, nil
		}
	}
	failure := err
	if replaced {
		// Never run the old step on the new step's smaller reservation.
		if err := reservation.Replace(r.from.Work); err != nil {
			var none C
			err = fmt.Errorf("transcode: picture change failed: %w", errors.Join(failure, err))
			r.done <- RetuneResult{Err: err}
			return none, err
		}
	}
	child, err := start(r.from)
	if err != nil {
		err = fmt.Errorf("transcode: picture change failed: %w", errors.Join(failure, err))
		r.done <- RetuneResult{Err: err}
		return child, err
	}
	r.done <- RetuneResult{Err: failure}
	return child, nil
}

// NewestLag is how late the newest segment became available, and its number.
func (s *continuousSegmentIndex) NewestLag() (seq int64, lag time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next - 1, s.lag
}

var _ interface {
	Retune(to, from RetuneStep) <-chan RetuneResult
} = (*continuousEncoder)(nil)
