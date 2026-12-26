package transcode

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const encoderLifetimeCapacity = 1024
const encoderWorkCapacity = 64
const encoderCleanupWorkers = 4

var ErrEncoderCapacity = errors.New("transcode: encoder retirement capacity exhausted")

// Admission is process-wide: a stuck manager cannot escape the bound by being
// replaced. Every queued detach/cleanup already owns one of these slots.
var encoderCleanup = struct {
	once  sync.Once
	slots chan struct{}
	jobs  chan *encoderLifetime
	dirs  sync.Map
}{slots: make(chan struct{}, encoderLifetimeCapacity), jobs: make(chan *encoderLifetime, encoderLifetimeCapacity)}

type encoderLifetime struct {
	m               *Manager
	id              string
	mu              sync.Mutex
	session         *Session
	work            int
	sealed          bool
	detached        bool
	queued          bool
	terminal        bool
	started         bool
	input           core.EncoderInputLease
	inputClaimed    bool
	inputDrained    bool
	inputSealIssued bool
	inputError      error
	cleanup         error
	proof           error
	done            chan struct{}
	cancel          chan struct{}
	encoding        atomic.Bool
	everEncoded     bool
	runs            atomic.Int32
	multiviewGroup  string
	viewer          string
}

type encoderWork struct {
	once  sync.Once
	life  *encoderLifetime
	after func()
}

// reservePlaybackEncoder retries the lifetime limit after retiring an idle
// playback encoder. The shared video slot check still runs at admission.
func (m *Manager) reservePlaybackEncoder(ctx context.Context) (*encoderLifetime, error) {
	life, err := m.reserveEncoder()
	if !errors.Is(err, ErrEncoderCapacity) || ctx.Err() != nil {
		return life, err
	}
	m.mu.Lock()
	m.reclaimAbandonedLocked(ctx, "", "", false)
	m.mu.Unlock()
	return m.reserveEncoder()
}

func (m *Manager) reserveEncoder() (*encoderLifetime, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("transcode: manager closed")
	}
	limit := m.encoderLimit
	if limit <= 0 {
		limit = encoderLifetimeCapacity
	}
	if len(m.encoders) >= limit {
		return nil, ErrEncoderCapacity
	}
	select {
	case encoderCleanup.slots <- struct{}{}:
	default:
		return nil, ErrEncoderCapacity
	}
	encoderCleanup.once.Do(func() {
		for i := 0; i < encoderCleanupWorkers; i++ {
			go func() {
				for life := range encoderCleanup.jobs {
					life.advance()
				}
			}()
		}
	})
	// Start and detach each have a reserved ticket. No post-seal allocation
	// is necessary to stop a process that returns late from Start.
	l := &encoderLifetime{m: m, work: 2, done: make(chan struct{}), cancel: make(chan struct{})}
	if m.encoders == nil {
		m.encoders = make(map[*encoderLifetime]struct{})
	}
	m.encoders[l] = struct{}{}
	return l, nil
}

func (l *encoderLifetime) attach(s *Session) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sealed {
		return false
	}
	if _, exists := encoderCleanup.dirs.LoadOrStore(s.dir, l); exists {
		return false
	}
	l.session = s
	return true
}

func (l *encoderLifetime) reserve(n int) ([]*encoderWork, error) {
	if l == nil { // package tests may construct a non-running Session directly
		return make([]*encoderWork, n), nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sealed {
		return nil, errors.New("transcode: session closed")
	}
	if l.work+n > encoderWorkCapacity {
		return nil, ErrEncoderCapacity
	}
	l.work += n
	work := make([]*encoderWork, n)
	for i := range work {
		work[i] = &encoderWork{life: l}
	}
	return work, nil
}

func (w *encoderWork) finish() {
	if w == nil {
		return
	}
	w.once.Do(func() {
		if w.after != nil {
			w.after()
		}
		w.life.finishWork()
	})
}
func (l *encoderLifetime) finishWork() {
	l.mu.Lock()
	l.work--
	l.queueLocked()
	l.mu.Unlock()
}
func (l *encoderLifetime) queueLocked() {
	if l.sealed && !l.queued && !l.terminal && (!l.detached || l.work == 0 || (l.inputClaimed && !l.inputDrained && !l.inputSealIssued && l.work == 1)) {
		l.queued = true
		encoderCleanup.jobs <- l // one queued job per admitted lifetime
	}
}
func (l *encoderLifetime) seal() bool {
	l.mu.Lock()
	newlySealed := !l.sealed
	if newlySealed {
		l.sealed = true
		if l.inputClaimed && !l.inputDrained && l.everEncoded {
			l.encoding.Store(true)
		}
		close(l.cancel)
	}
	l.queueLocked()
	l.mu.Unlock()
	return newlySealed
}
func (l *encoderLifetime) advance() {
	l.mu.Lock()
	s, detached := l.session, l.detached
	l.mu.Unlock()
	if !detached {
		if s != nil {
			s.mu.Lock()
			s.closed = true
			if s.resumeWarm != nil {
				s.resumeWarm.encoder.seal()
			}
			s.stopRunForLocked("session close")
			s.releaseContinuationLocked()
			s.broadcastLocked()
			s.mu.Unlock()
		}
		l.mu.Lock()
		l.detached = true
		l.queued = false
		l.work-- // reserved detach ticket
		l.queueLocked()
		l.mu.Unlock()
		return
	}
	l.mu.Lock()
	if l.inputClaimed && !l.inputDrained && !l.inputSealIssued && l.work == 1 {
		l.inputSealIssued = true
		l.queued = false
		input := l.input
		l.mu.Unlock()
		// Actual work has drained excluding its reserved input ticket. Never
		// park a cleanup worker on input producers or wait on our own ticket.
		input.SealInput()
		return
	}
	err := l.inputError
	l.mu.Unlock()
	if err == nil && s != nil {
		s.saveReplayOpening()
		remove := s.m.encoderRemove
		if remove == nil {
			remove = removeAllRetry
		}
		err = remove(s.dir)
		if err == nil {
			encoderCleanup.dirs.Delete(s.dir)
			s.log.Info("session closed", "age", time.Since(s.created).Round(time.Second))
		}
	}
	// Cleanup errors retain the directory reservation and encoder charge,
	// but drained work no longer needs the session or its input references.
	if s != nil {
		s.m.forget(s)
	}
	l.mu.Lock()
	l.session = nil
	l.input = nil
	l.cleanup = err
	l.proof = err
	if l.proof == nil && l.started && !l.inputClaimed {
		// Missing optional input proof cannot authorize full retirement.
		// Proven legacy process/directory cleanup can release its own charge.
		l.proof = core.ErrEncoderInputUnverified
	}
	l.terminal = true
	removed := false
	if err == nil {
		l.m.mu.Lock()
		delete(l.m.encoders, l)
		if l.m.encoderIDs[l.id] == l {
			delete(l.m.encoderIDs, l.id)
		}
		l.m.notifySlotsLocked()
		l.m.mu.Unlock()
		<-encoderCleanup.slots
		removed = true
	}
	close(l.done)
	l.mu.Unlock()
	if removed {
		l.m.closeRetiredHardwareIfIdle()
	}
}
func (l *encoderLifetime) EncoderDone() <-chan struct{} { return l.done }
func (l *encoderLifetime) EncoderErr() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.terminal {
		return core.ErrEncoderPending
	}
	return l.proof
}
func (l *encoderLifetime) legacyResult() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.terminal {
		return core.ErrEncoderPending
	}
	return l.cleanup
}
func (m *Manager) encoderWait() time.Duration {
	if m.encoderTimeout > 0 {
		return m.encoderTimeout
	}
	return 10 * time.Second
}

// RetireForVersionSwitch seals the exact outgoing lifetime, including an
// unpublished start. The caller supplies a short wait budget. The lifetime
// stays charged and keeps its ID until cleanup proves the output is retired.
func (m *Manager) RetireForVersionSwitch(ctx context.Context, id string) error {
	m.mu.Lock()
	life := m.encoderIDs[id]
	m.mu.Unlock()
	if life == nil {
		return ctx.Err()
	}
	life.seal()
	select {
	case <-life.done:
		return life.legacyResult()
	case <-ctx.Done():
		return core.ErrEncoderPending
	}
}

func (s *Session) EncoderRetirement() core.EncoderRetirement { return s.encoder }
func (s *Session) RetireEncoder() error {
	if s.encoder == nil {
		return errors.New("transcode: session has no encoder responsibility")
	}
	s.encoder.seal()
	return nil
}
func (m *Manager) StartHLSOwned(ctx context.Context, req core.HLSRequest) (core.HLSSession, core.EncoderRetirement, error) {
	if req.Resume != nil {
		resume := *req.Resume
		req.Resume = &resume
	}
	req.RecoveryStart = core.CloneRecoveryStart(req.RecoveryStart)
	l, err := m.reservePlaybackEncoder(ctx)
	if err != nil {
		return nil, nil, err
	}
	type result struct {
		s   core.HLSSession
		err error
	}
	resultCh := make(chan result, 1)
	go func() {
		s, err := m.startHLS(ctx, req, l, req.SessionID)
		if ctx.Err() != nil {
			l.seal()
			s, err = nil, ctx.Err()
		}
		resultCh <- result{s, err}
	}()
	select {
	case r := <-resultCh:
		return r.s, l, r.err
	case <-ctx.Done():
		l.seal()
		return nil, l, ctx.Err()
	}
}

var _ core.OwnedTranscoder = (*Manager)(nil)
var _ core.OwnedEncoderSession = (*Session)(nil)

func (l *encoderLifetime) isSealed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sealed
}
func (l *encoderLifetime) markStarted() {
	if l != nil {
		l.mu.Lock()
		l.started = true
		l.mu.Unlock()
	}
}
func (l *encoderLifetime) runWork(encoding bool) ([]*encoderWork, error) {
	// Exit, ordinary stop/serving, and the independent cancellation fence
	// each own a ticket. Process exit cannot prove that Stop has returned.
	work, err := l.reserve(3)
	if err != nil || l == nil {
		return work, err
	}
	releaseCalibration := vaapiCalibration.beginEncode()
	var remaining atomic.Int32
	remaining.Store(3)
	if encoding {
		l.runs.Add(1)
		l.mu.Lock()
		l.everEncoded = true
		if l.sealed && l.inputClaimed && !l.inputDrained {
			l.encoding.Store(true)
		}
		l.mu.Unlock()
	}
	for _, w := range work {
		w.after = func() {
			if remaining.Add(-1) != 0 {
				return
			}
			releaseCalibration()
			if encoding && l.runs.Add(-1) == 0 && !l.encoding.Load() {
				l.m.mu.Lock()
				l.m.notifySlotsLocked()
				l.m.mu.Unlock()
			}
		}
	}
	return work, nil
}

// runEncoderPreflight owns probes started before a Session is published.
// Supersession cancels them, but retirement still waits for Run to reap the
// process; cancellation alone is not evidence that an input producer exited.
func (m *Manager) runEncoderPreflight(ctx context.Context, life *encoderLifetime, cmd Command) error {
	work, err := life.reserve(1)
	if err != nil {
		return err
	}
	defer work[0].finish()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if life != nil {
		go func() {
			select {
			case <-life.cancel:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	life.markStarted()
	return m.runner.Run(ctx, cmd)
}

func (s *Session) encoderRun(ctx context.Context, cmd Command) error {
	work, err := s.encoder.reserve(1)
	if err != nil {
		return err
	}
	defer work[0].finish()
	s.encoder.markStarted()
	return s.m.runner.Run(ctx, cmd)
}

// claimEncoderID linearizes same-ID replacement within this Manager before
// any backend/directory work. A prior admitted start must retire too, even if it never published.
func (m *Manager) claimEncoderID(ctx context.Context, id string, life *encoderLifetime) error {
	timer := time.NewTimer(m.encoderWait())
	defer timer.Stop()
	for {
		life.mu.Lock()
		m.mu.Lock()
		if life.sealed || m.closed {
			m.mu.Unlock()
			life.mu.Unlock()
			return errors.New("transcode: session closed")
		}
		if m.encoderIDs == nil {
			m.encoderIDs = make(map[string]*encoderLifetime)
		}
		prior := m.encoderIDs[id]
		if prior == nil {
			life.id = id
			m.encoderIDs[id] = life
			m.mu.Unlock()
			life.mu.Unlock()
			return nil
		}
		m.mu.Unlock()
		life.mu.Unlock()
		prior.seal()
		select {
		case <-prior.done:
			if err := prior.legacyResult(); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-life.cancel:
			return errors.New("transcode: session closed")
		case <-timer.C:
			return core.ErrEncoderPending
		}
	}
}

func (l *encoderLifetime) installInput(input core.EncoderInputLease) error {
	work, err := l.reserve(1)
	if err != nil {
		return err
	}
	// Reserve before claim, including a callback racing ClaimInput's return.
	l.mu.Lock()
	l.input = input
	l.mu.Unlock()
	err = input.ClaimInput(func(inputErr error) {
		l.mu.Lock()
		l.inputDrained = true
		l.inputError = inputErr
		l.mu.Unlock()
		work[0].finish()
	})
	if err != nil {
		l.mu.Lock()
		l.input = nil
		l.mu.Unlock()
		work[0].finish() // failed claim guarantees no later callback
		return err
	}
	l.mu.Lock()
	l.inputClaimed = true
	l.queueLocked()
	l.mu.Unlock()
	return nil
}

func (l *encoderLifetime) decisionEncoding(encoding bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if !l.sealed {
		l.encoding.Store(encoding)
	}
	l.mu.Unlock()
}

// fenceProcess bypasses session locks and the shared cleanup queue. A blocked
// response or unrelated cleanup must never keep an expired encoder running.
// Its pre-reserved ticket retains responsibility until this Stop call returns,
// even if a separate process-exit watcher has already finished.
func (l *encoderLifetime) fenceProcess(p Process, work *encoderWork) {
	if l == nil || p == nil {
		work.finish()
		return
	}
	go func() {
		defer work.finish()
		select {
		case <-l.cancel:
			p.Stop()
		case <-p.Done():
		}
	}()
}
