package livetv

import (
	"context"
	"errors"
	"sort"

	"github.com/braedonsaunders/ether/internal/transcode"
)

type recordingInput struct {
	ref   providerInputRef
	login *loginLease
}

type viewerCapacity struct {
	account string
	entry   authEntry
	userID  int64
	encoder bool
}

// A tune may displace at most one recording, across all fallback inputs and
// local limits. The caller retries only the acquisition that failed.
func (tx *deviceSwitch) yieldRecording(ctx context.Context, capacity viewerCapacity) bool {
	if tx.s.recorder == nil || ctx.Err() != nil || ctx.Value(dvrTuneKey{}) != nil || !tx.yielded.CompareAndSwap(false, true) {
		return false
	}
	stopped, released := tx.s.recorder.yieldSession(ctx, capacity)
	if !stopped {
		tx.yielded.Store(false)
	}
	return released
}

func (tx *deviceSwitch) retryEncoder(ctx context.Context, start func() error) error {
	err := start()
	if errors.Is(err, transcode.ErrTooManyTranscodes) && tx.yieldRecording(ctx, viewerCapacity{encoder: true}) {
		tx.s.broadcasts.yieldIdleForCapacity(ctx, nil)
		return start()
	}
	return err
}

func (d *dvrRuntime) yieldSession(ctx context.Context, capacity viewerCapacity) (stopped, released bool) {
	type candidate struct {
		id, jobID string
		priority  int
	}
	s := d.s
	d.mu.Lock()
	candidates := make([]candidate, 0, len(d.active))
	for jobID, rec := range d.active {
		if id := rec.session.Load(); id != nil && (capacity.userID == 0 || rec.userID == capacity.userID) {
			candidates = append(candidates, candidate{*id, jobID, rec.job.Priority})
		}
	}
	d.mu.Unlock()
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.priority != b.priority {
			return a.priority < b.priority
		}
		return a.jobID < b.jobID
	})
	for _, c := range candidates {
		s.mu.Lock()
		ss := s.sessions[c.id]
		if ss == nil || ctx.Err() != nil {
			s.mu.Unlock()
			continue
		}
		ss.mu.Lock()
		var input *recordingInput
		broadcast := ss.broadcast
		eligible := ss.ready && !ss.closed
		switch {
		case eligible && capacity.account != "":
			input = s.claimRecordingInput(ss, capacity)
			eligible = input != nil
		case eligible && capacity.encoder:
			eligible = s.claimRecordingEncoder(ss)
		}
		if !eligible {
			ss.mu.Unlock()
			s.mu.Unlock()
			continue
		}
		delete(s.sessions, c.id)
		ss.closed = true
		s.mu.Unlock()
		ss.cancelWork()
		ss.releaseClosedLocked(s, false, false)
		if broadcast != nil && capacity.encoder {
			s.broadcasts.discardCold(broadcast.broadcast)
		}
		s.notifySessionsChanged()
		return true, input == nil || s.inputRelay.taps.inputReleased(input.ref)
	}
	return false, false
}

// claimRecordingInput runs with the session locked. Shared producers also
// need their attachment lock so a viewer cannot join during retirement.
func (s *Service) claimRecordingInput(ss *session, capacity viewerCapacity) *recordingInput {
	claim := func(input *recordingInput) *recordingInput {
		if input == nil || input.ref.source != capacity.account {
			return nil
		}
		if capacity.entry.pool != nil && (capacity.entry.pool.LoginPool || len(capacity.entry.pool.Logins) != 0) {
			s.loginPool.mu.Lock()
			single := input.login != nil && input.login.refs == 1 && !input.login.lost.Load()
			s.loginPool.mu.Unlock()
			if !single {
				return nil
			}
		}
		if s.inputRelay.taps.retireInput(input.ref, capacity.entry.limit) {
			return input
		}
		return nil
	}
	if lease := ss.broadcast; lease != nil {
		b := lease.broadcast
		p, ok := b.planner.(*providerBroadcastPlanner)
		if !ok {
			return nil
		}
		p.mu.Lock()
		link := p.link
		p.mu.Unlock()
		if link == nil {
			return nil
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.closed || b.viewers != 1 || b.attaching != 0 {
			return nil
		}
		input := claim(s.recordingGrant(link.ss))
		if input != nil {
			b.closed = true
			b.cancel()
		}
		return input
	}
	if owned := ss.owned; owned != nil && owned.passthrough != nil {
		sh := owned.passthrough
		st := &s.direct
		st.mu.Lock()
		defer st.mu.Unlock()
		if sh.refs != 1 || sh.ctx.Err() != nil {
			return nil
		}
		input := claim(sh.p.heldInput.Load())
		if input != nil {
			sh.cancel()
		}
		return input
	}
	if owned := ss.owned; owned != nil && owned.sharedRelay != nil {
		var input *recordingInput
		s.retireRecordingRelay(owned.sharedRelay, func() bool {
			input = claim(s.recordingGrant(owned.relay.sess.Load()))
			return input != nil
		})
		return input
	}
	return claim(s.recordingGrant(ss))
}

func (s *Service) claimRecordingEncoder(ss *session) bool {
	if lease := ss.broadcast; lease != nil {
		b := lease.broadcast
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.closed || b.viewers != 1 || b.attaching != 0 {
			return false
		}
		b.closed = true
		b.cancel()
		return true
	}
	if ss.owned == nil || ss.owned.relay == nil {
		return false
	}
	if sh := ss.owned.sharedRelay; sh != nil {
		return s.retireRecordingRelay(sh, func() bool { return true })
	}
	return true
}

func (s *Service) retireRecordingRelay(sh *sharedRelay, claim func() bool) bool {
	s.direct.mu.Lock()
	defer s.direct.mu.Unlock()
	if sh.refs != 1 || sh.stopping != nil || !claim() {
		return false
	}
	sh.stopping = make(chan struct{})
	sh.retiring = true
	return true
}

func (s *Service) recordingGrant(ss *session) *recordingInput {
	if g := s.healthGrant(ss); g != nil && g.releaseSlot != nil {
		return &recordingInput{ref: g.inputRef, login: g.login}
	}
	return nil
}
