package app

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// defaultUnlimitedRemotePoolCap bounds placement pool capacity for full servers
// whose local MaxTranscodes is 0 (unlimited) so placement accounting stays finite.
const defaultUnlimitedRemotePoolCap = 4

type remoteWorkerBackend interface {
	core.OwnedTranscoder
	SupportsDistributedRequest(core.HLSRequest) bool
	DistributedHardwareEncoder(core.HLSRequest) string
	HWAccel() core.HWAccel
	EncodingCount() int
	Stop(sessionID string)
	UpdateConfig(cfg config.Transcode)
	SetPauseRetention(d time.Duration)
	Close() error
}

type distributedSupportChecker interface {
	SupportsDistributedRequest(core.HLSRequest) bool
	DistributedHardwareEncoder(core.HLSRequest) string
	HWAccel() core.HWAccel
}

func (a *App) localHardwareEncoderWorking() bool {
	if a.transcoder == nil {
		return false
	}
	if a.cfg != nil && a.cfg.Get().Transcode.VideoTranscodingOff() {
		return false
	}
	return a.transcoder.WorkingHardwareEncoder()
}

func (a *App) localEncodingCount() int {
	if a.transcoder == nil {
		return 0
	}
	return a.transcoder.LocalEncodingCount()
}

func (a *App) localAcceptingRemoteTranscodes() bool {
	if a.cfg == nil {
		return false
	}
	cfg := a.cfg.Get()
	return cfg.Transcode.AcceptRemoteTranscodes && !a.autoPrivateLoopbackBlocked(*cfg) && !cfg.Transcode.VideoTranscodingOff() && a.localHardwareEncoderWorking() && !a.nodeDraining()
}

// localEncoderLimit is how many videos this node converts at once: the owner's
// number, or what the node worked out for itself. 0 means no limit.
func (a *App) localEncoderLimit() int {
	if a.transcoder != nil {
		return a.transcoder.VideoEncoderLimit()
	}
	if a.cfg == nil {
		return 0
	}
	return max(0, a.cfg.Get().Transcode.MaxTranscodes)
}

func (a *App) localVideoEncoderBusy() bool {
	if a.cfg == nil || a.transcoder == nil {
		return false
	}
	limit := a.localEncoderLimit()
	if limit <= 0 {
		return false
	}
	return a.localEncodingCount() >= limit
}

func (a *App) fullServerRemotePoolCapacity() int64 {
	limit := a.localEncoderLimit()
	if limit <= 0 {
		limit = defaultUnlimitedRemotePoolCap
	}
	poolCap := limit - a.localEncodingCount()
	if poolCap < 0 {
		poolCap = 0
	}
	return int64(poolCap)
}

func effectiveRemoteWorkerCap(cfg config.Config) int {
	if cfg.Transcode.MaxTranscodes > 0 {
		return cfg.Transcode.MaxTranscodes
	}
	return defaultUnlimitedRemotePoolCap
}

// sharedRemoteEncoder serves remote transcode requests on a full-server node
// while sharing the single local MaxTranscodes budget with a.transcoder and
// lazily creating an isolated private-worker transcode.Manager only when
// AcceptRemoteTranscodes is enabled and a working hardware encoder is present.
type sharedRemoteEncoder struct {
	mu     sync.Mutex
	initMu sync.Mutex
	closed bool
	worker remoteWorkerBackend

	cfgFunc             func() config.Config
	hwWorkingFunc       func() bool
	loopbackBlockedFunc func(config.Config) bool
	acquireSlotFunc     func(ctx context.Context, onPreempt func()) (func(), error)
	fallbackChecker     distributedSupportChecker
	newWorkerFunc       func(cfg config.Config) (remoteWorkerBackend, error)
	onSlotChange        func()
	onPreemptNotify     func(sessionID string)
}

func (s *sharedRemoteEncoder) setPreemptNotify(fn func(sessionID string)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onPreemptNotify = fn
	s.mu.Unlock()
}

func (s *sharedRemoteEncoder) notifyPreempted(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	fn := s.onPreemptNotify
	s.mu.Unlock()
	if fn != nil {
		fn(sessionID)
	}
}

func newSharedRemoteEncoder(a *App) *sharedRemoteEncoder {
	s := &sharedRemoteEncoder{
		cfgFunc: func() config.Config {
			if a.cfg == nil {
				return config.Config{}
			}
			return a.cfg.Read()
		},
		hwWorkingFunc:       a.localHardwareEncoderWorking,
		loopbackBlockedFunc: a.autoPrivateLoopbackBlocked,
		onSlotChange: func() {
			if beat, ok := a.cluster.(interface{ Beat() }); ok {
				beat.Beat()
			}
			a.wakePrivateReconcile()
		},
	}
	if a.transcoder != nil {
		s.fallbackChecker = a.transcoder
	}
	s.acquireSlotFunc = func(ctx context.Context, onPreempt func()) (func(), error) {
		if a.transcoder == nil {
			return nil, core.ErrNotAvailable
		}
		return a.transcoder.AcquireRemoteSlot(ctx, onPreempt)
	}
	s.newWorkerFunc = func(cfg config.Config) (remoteWorkerBackend, error) {
		if a.transcoder == nil {
			return nil, core.ErrNotAvailable
		}
		tc := privateEncoderConfig(cfg, effectiveRemoteWorkerCap(cfg))
		w, err := transcode.New(
			tc,
			a.log.With("component", "private-shared-encoder"),
			transcode.WithMemoryCache(a.memoryCache),
			transcode.WithPauseRetention(cfg.Server.PausedStreamRetention()),
			transcode.WithDecodeStore(a.db),
			transcode.WithCapabilityIdentity(a.clusterNodeID(), a.opts.Version),
			transcode.WithCPULoad(a.transcodeCPUPercent),
			transcode.WithRuntimeDir(filepath.Join(a.opts.DataDir, "tools")),
			transcode.WithHardwareCapabilitySource(a.transcoder),
			transcode.WithHardwareOnly(),
		)
		if err != nil {
			return nil, err
		}
		// Propagate runtime hardware encoder failures from remote encodes to
		// the primary transcoder so the node drops out of the accepting pool.
		w.OnChange(func() {
			if a.transcoder != nil && !w.WorkingHardwareEncoder() {
				hw := w.HWAccel()
				if hw.Name == "" || hw.Name == transcode.AccelNone {
					hw = a.transcoder.HWAccel()
				}
				a.transcoder.RecordHardwareFailure(hw)
			}
			if beat, ok := a.cluster.(interface{ Beat() }); ok {
				beat.Beat()
			}
			a.wakePrivateReconcile()
		})
		return w, nil
	}
	return s
}

func (s *sharedRemoteEncoder) accepting() bool {
	if s == nil || s.cfgFunc == nil || s.hwWorkingFunc == nil {
		return false
	}
	cfg := s.cfgFunc()
	if s.loopbackBlockedFunc != nil && s.loopbackBlockedFunc(cfg) {
		return false
	}
	return cfg.Transcode.AcceptRemoteTranscodes && !cfg.Transcode.VideoTranscodingOff() && s.hwWorkingFunc()
}

func (s *sharedRemoteEncoder) currentWorker() remoteWorkerBackend {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return s.worker
}

func (s *sharedRemoteEncoder) ensureWorker() (remoteWorkerBackend, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, core.ErrNotAvailable
	}
	if s.worker != nil {
		w := s.worker
		s.mu.Unlock()
		return w, nil
	}
	s.mu.Unlock()

	if !s.accepting() {
		return nil, core.ErrNotAvailable
	}

	s.initMu.Lock()
	defer s.initMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, core.ErrNotAvailable
	}
	if s.worker != nil {
		w := s.worker
		s.mu.Unlock()
		return w, nil
	}
	s.mu.Unlock()

	if !s.accepting() || s.newWorkerFunc == nil {
		return nil, core.ErrNotAvailable
	}
	w, err := s.newWorkerFunc(s.cfgFunc())
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = w.Close()
		return nil, core.ErrNotAvailable
	}
	s.worker = w
	s.mu.Unlock()
	return w, nil
}

func (s *sharedRemoteEncoder) checker() distributedSupportChecker {
	if w := s.currentWorker(); w != nil {
		return w
	}
	if s.newWorkerFunc != nil {
		if w, err := s.ensureWorker(); err == nil && w != nil {
			return w
		}
	}
	return s.fallbackChecker
}

func (s *sharedRemoteEncoder) SupportsDistributedRequest(req core.HLSRequest) bool {
	if !s.accepting() {
		return false
	}
	c := s.checker()
	if c == nil || !c.SupportsDistributedRequest(req) {
		return false
	}
	// A full server accepts remote video transcodes only when its hardware
	// encoder can actually encode the request (never silently falling back to
	// CPU for remote peers).
	if req.Decision.EncodesVideo(req.Info) && c.DistributedHardwareEncoder(req) == "" {
		return false
	}
	return true
}

func (s *sharedRemoteEncoder) DistributedHardwareEncoder(req core.HLSRequest) string {
	if !s.accepting() {
		return ""
	}
	c := s.checker()
	if c == nil {
		return ""
	}
	return c.DistributedHardwareEncoder(req)
}

var closedEncoderDone = func() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// completedEncoderRetirement proves that a denied StartHLSOwned never launched
// an encoder process or retained input producers, so remotetranscode.Worker
// retires the execution and frees its placement claim immediately instead of
// leaving it permanently pending.
type completedEncoderRetirement struct{}

func (completedEncoderRetirement) EncoderDone() <-chan struct{} { return closedEncoderDone }
func (completedEncoderRetirement) EncoderErr() error            { return nil }

// preflightDistributedRequest clears execution-time fields populated by the
// remote worker (gateway lease, local gateway URL, execution session IDs) so
// DistributedHardwareEncoder evaluates the same plan shape checked during
// capability preflight.
func preflightDistributedRequest(req core.HLSRequest) core.HLSRequest {
	req.InputLease = nil
	req.InputURL = ""
	req.SessionID = ""
	req.ManifestSessionID = ""
	return req
}

func (s *sharedRemoteEncoder) StartHLSOwned(ctx context.Context, req core.HLSRequest) (core.HLSSession, core.EncoderRetirement, error) {
	if !s.accepting() {
		return nil, completedEncoderRetirement{}, core.ErrNotAvailable
	}
	w, err := s.ensureWorker()
	if err != nil {
		return nil, completedEncoderRetirement{}, err
	}
	encodesVideo := req.Decision.EncodesVideo(req.Info)
	if encodesVideo && w.DistributedHardwareEncoder(preflightDistributedRequest(req)) == "" {
		return nil, completedEncoderRetirement{}, core.ErrNotAvailable
	}
	if !encodesVideo || s.acquireSlotFunc == nil {
		hs, token, err := w.StartHLSOwned(ctx, req)
		if err != nil && token == nil {
			return nil, completedEncoderRetirement{}, err
		}
		return hs, token, err
	}

	sessionID := req.SessionID
	publicSessionID := req.ManifestSessionID
	if publicSessionID == "" {
		publicSessionID = sessionID
	}
	var (
		stateMu     sync.Mutex
		started     bool
		preempted   bool
		releaseOnce sync.Once
		rawRelease  func()
	)
	release := func() {
		releaseOnce.Do(func() {
			if rawRelease != nil {
				rawRelease()
			}
			if s.onSlotChange != nil {
				s.onSlotChange()
			}
		})
	}
	onPreempt := func() {
		stateMu.Lock()
		preempted = true
		isStarted := started
		stateMu.Unlock()
		if isStarted {
			w.Stop(sessionID)
			s.notifyPreempted(publicSessionID)
		}
	}

	rawRelease, err = s.acquireSlotFunc(ctx, onPreempt)
	if err != nil {
		return nil, completedEncoderRetirement{}, err
	}
	if s.onSlotChange != nil {
		s.onSlotChange()
	}

	stateMu.Lock()
	alreadyPreempted := preempted
	stateMu.Unlock()
	if alreadyPreempted {
		release()
		return nil, completedEncoderRetirement{}, transcode.ErrTooManyTranscodes
	}

	hs, token, err := w.StartHLSOwned(ctx, req)
	if err != nil {
		if token != nil && token.EncoderDone() != nil {
			go func() {
				<-token.EncoderDone()
				release()
			}()
			return nil, token, err
		}
		release()
		return nil, completedEncoderRetirement{}, err
	}

	stateMu.Lock()
	started = true
	wasPreempted := preempted
	stateMu.Unlock()
	if wasPreempted {
		w.Stop(sessionID)
		s.notifyPreempted(publicSessionID)
	}

	if token != nil && token.EncoderDone() != nil {
		go func() {
			<-token.EncoderDone()
			release()
			if hwCheck, ok := w.(interface{ WorkingHardwareEncoder() bool }); ok && !hwCheck.WorkingHardwareEncoder() {
				s.notifyPreempted(publicSessionID)
			}
		}()
	} else {
		release()
	}
	return hs, token, nil
}

func (s *sharedRemoteEncoder) HWAccel() core.HWAccel {
	if s == nil {
		return core.HWAccel{Name: transcode.AccelNone}
	}
	if w := s.currentWorker(); w != nil {
		return w.HWAccel()
	}
	if s.fallbackChecker != nil {
		return s.fallbackChecker.HWAccel()
	}
	return core.HWAccel{Name: transcode.AccelNone}
}

func (s *sharedRemoteEncoder) EncodingCount() int {
	if s == nil {
		return 0
	}
	if w := s.currentWorker(); w != nil {
		return w.EncodingCount()
	}
	return 0
}

func (s *sharedRemoteEncoder) UpdateConfig(cfg config.Config) {
	if s == nil {
		return
	}
	if w := s.currentWorker(); w != nil {
		w.UpdateConfig(privateEncoderConfig(cfg, effectiveRemoteWorkerCap(cfg)))
		w.SetPauseRetention(cfg.Server.PausedStreamRetention())
	}
}

func (s *sharedRemoteEncoder) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.closed = true
	w := s.worker
	s.worker = nil
	s.mu.Unlock()
	if w != nil {
		return w.Close()
	}
	return nil
}
