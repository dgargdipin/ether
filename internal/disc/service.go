package disc

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
)

var (
	ErrNotFound = errors.New("disc session not found")
	ErrCapacity = errors.New("disc session capacity reached")
	// ErrViewerCapacity is the per-viewer cap; it also matches ErrCapacity.
	ErrViewerCapacity = fmt.Errorf("%w: viewer already has the maximum open disc menus", ErrCapacity)
	ErrUnsupported    = errors.New("disc menus unavailable for this source")
	ErrNeedsBDJ       = fmt.Errorf("%w: this disc needs Blu-ray Java menus", ErrUnsupported)
	// ErrMenuResourcesMissing marks a BD-J disc whose release carries no image
	// the menu could draw, so opening it would show invisible buttons.
	ErrMenuResourcesMissing  = fmt.Errorf("%w: this disc's menu graphics are missing", ErrUnsupported)
	ErrInvalid               = errors.New("invalid disc request")
	ErrBackgroundUnavailable = errors.New("disc menu background video unavailable")
)

// WarmMenuUnavailable indicates that the retained runtime could not open an authored menu.
type WarmMenuUnavailable struct{}

func (WarmMenuUnavailable) Error() string { return "warm disc menu unavailable" }

// NavigationNotReady indicates a retryable input rejection before BD-J navigation starts.
type NavigationNotReady struct{}

func (NavigationNotReady) Error() string { return "disc navigation is not ready" }

type StaleRevision struct{ Session DiscSession }

func (StaleRevision) Error() string { return "stale disc revision" }

type Owner struct {
	Viewer int64
	Grant  string
}

type ServiceOptions struct {
	Factories                 map[DiscFormat]Factory
	Enabled                   func() bool
	Logger                    *slog.Logger
	MaxPerViewer, MaxSessions int
	Idle, Poll                time.Duration
}

type Service struct {
	ctx      context.Context
	cancel   context.CancelFunc
	opts     ServiceOptions
	key      [32]byte
	mu       sync.Mutex
	sessions map[string]*session
	final    map[string]finalSession
	wg       sync.WaitGroup
}

type session struct {
	stateMu      sync.Mutex
	position     func() *float64
	mediaAccess  func(context.Context) error
	stream       http.Handler
	owner        Owner
	id           string
	log          *slog.Logger
	ctx          context.Context
	cancel       context.CancelFunc
	done         chan struct{}
	notify       chan struct{}
	touch        chan struct{}
	mu           sync.Mutex
	engine       Engine
	cleanup      func()
	binding      Binding
	mounted      Disc
	value        DiscSession
	changed      chan struct{}
	assetsMu     sync.Mutex
	assets       map[string]Asset
	assetBytes   int
	bind         Bind
	request      DiscSessionRequest
	operation    context.Context
	discardFinal bool // guarded by Service.mu
}

type finalSession struct {
	owner   Owner
	value   DiscSession
	expires time.Time
}

type Asset struct {
	ContentType string
	Data        []byte
}

// Binding is prepared after reserving capacity. Close releases resources
// owned by the binding, including any playback workers it admitted.
type Binding struct {
	// MediaAccess revalidates access to signed assets and streams.
	MediaAccess func(context.Context) error
	// Position yields the latest observed position on the current play plan.
	Position  func() *float64
	Format    DiscFormat
	Source    Source
	Playback  func(context.Context, PlaybackTarget) (PlaybackPlan, error)
	MenuStill func(context.Context, PlaybackTarget) (string, []byte, error)
	// RequiresBDJ records a late HDMV-to-BD-J transfer against the retained
	// release so it is no longer advertised as a standard Blu-ray menu.
	RequiresBDJ func()
	// AuthorizeBDJ checks the current video encode policy before Java starts.
	AuthorizeBDJ func() error
	// Retry opens the next bounded authored-disc candidate. It is present only
	// for automatic selection and never falls back to ordinary video.
	Retry func(context.Context, context.Context) (Binding, error)
	Close func()
}

type Bind func(operation, lifetime context.Context) (Binding, error)

const idleTimeoutReason = "idle_timeout"

func NewService(ctx context.Context, opts ServiceOptions) *Service {
	if opts.MaxPerViewer <= 0 {
		opts.MaxPerViewer = 2
	}
	if opts.MaxSessions <= 0 {
		opts.MaxSessions = 16
	}
	if opts.Idle <= 0 {
		opts.Idle = 10 * time.Minute
	}
	if opts.Poll <= 0 {
		opts.Poll = 15 * time.Second
	}
	factories := make(map[DiscFormat]Factory, len(opts.Factories))
	for _, f := range []DiscFormat{DVD, HDMV, BDJ} {
		if opts.Factories[f] != nil {
			factories[f] = opts.Factories[f]
		}
	}
	opts.Factories = factories
	ctx, cancel := context.WithCancel(ctx)
	s := &Service{ctx: ctx, cancel: cancel, opts: opts, sessions: make(map[string]*session), final: make(map[string]finalSession)}
	_, _ = rand.Read(s.key[:])
	return s
}

func (s *Service) Feature() DiscMenusFeature {
	if s.opts.Enabled != nil && !s.opts.Enabled() {
		return DiscMenusFeature{Available: false, Reason: "disabled", Version: 1, Formats: []DiscFormat{}}
	}
	formats := make([]DiscFormat, 0, len(s.opts.Factories))
	for f, factory := range s.opts.Factories {
		// DVD and HDMV are built in; their factory presence is the capability.
		// Only BD-J has an optional runtime whose availability can change.
		if f != BDJ {
			formats = append(formats, f)
			continue
		}
		engine := factory()
		if engine == nil {
			continue
		}
		if available, ok := engine.(FeatureAvailability); ok && !available.DiscMenuAvailable() {
			_ = engine.Close()
			continue
		}
		_ = engine.Close()
		formats = append(formats, f)
	}
	slices.Sort(formats)
	return DiscMenusFeature{Available: len(formats) > 0, Version: 1, Formats: formats}
}

func shutdownState() DiscState {
	return DiscState{Mode: Ended, Reason: "server_shutdown", Message: "The server is shutting down. Reopen the disc menu when it is available."}
}

func (s *Service) Close() {
	s.mu.Lock()
	for _, ss := range s.sessions {
		ss.setState(shutdownState())
	}
	s.cancel()
	clear(s.final)
	s.mu.Unlock()
	s.wg.Wait()
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *Service) Create(ctx context.Context, owner Owner, req DiscSessionRequest, bind Bind) (DiscSession, error) {
	if s.opts.Enabled != nil && !s.opts.Enabled() {
		return DiscSession{}, ErrUnsupported
	}
	if req.TitleID == "" || (req.Start != "firstPlay" && req.Start != "topMenu") ||
		req.Viewport.Width <= 0 || req.Viewport.Height <= 0 || req.Viewport.Width > 8192 || req.Viewport.Height > 8192 {
		return DiscSession{}, ErrInvalid
	}
	if bind == nil || len(s.opts.Factories) == 0 {
		return DiscSession{}, ErrUnsupported
	}
	ss, existing, err := s.reserve(ctx, owner, req)
	if err != nil {
		return DiscSession{}, err
	}
	if existing != nil {
		value, _ := existing.snapshot()
		return value, nil
	}
	ss.bind = bind
	// Keep request values (locale, device and authorization memoization) but do
	// not let the POST lifetime cancel preparation after its response is sent.
	ss.operation = context.WithoutCancel(ctx)
	still, err := preparingStill(req.Viewport)
	if err != nil {
		s.abandon(ss)
		return DiscSession{}, err
	}
	url, err := s.addAsset(ss, "image/png", still)
	if err != nil {
		s.abandon(ss)
		return DiscSession{}, err
	}
	ss.setState(preparingState(req.Viewport, url))
	signal(ss.touch)
	value, _ := ss.snapshot()
	go s.run(ss)
	return value, nil
}

// reserve admits a new session for owner. A device that opens a disc screen
// again has left its previous one, even when it never sent DELETE (a crash,
// backgrounding, a route bug), so its earlier sessions are torn down first and
// only then do the per-viewer and server caps apply. Other devices of the same
// viewer keep their sessions. A retry carrying the idempotency key of a live
// session returns that session instead of replacing it.
func (s *Service) reserve(ctx context.Context, owner Owner, req DiscSessionRequest) (*session, *session, error) {
	for {
		s.mu.Lock()
		if s.ctx.Err() != nil {
			s.mu.Unlock()
			return nil, nil, ErrUnsupported
		}
		var previous []*session
		count := 0
		for _, ss := range s.sessions {
			if ss.owner == owner {
				if req.IdempotencyKey != "" && ss.request.IdempotencyKey == req.IdempotencyKey && ss.ctx.Err() == nil {
					s.mu.Unlock()
					return nil, ss, nil
				}
				previous = append(previous, ss)
			}
			if ss.owner.Viewer == owner.Viewer {
				count++
			}
		}
		if len(previous) == 0 {
			if count >= s.opts.MaxPerViewer {
				s.mu.Unlock()
				return nil, nil, ErrViewerCapacity
			}
			if len(s.sessions) >= s.opts.MaxSessions {
				s.mu.Unlock()
				return nil, nil, ErrCapacity
			}
			sctx, cancel := context.WithCancel(s.ctx)
			ss := &session{owner: owner, id: rand.Text(), ctx: sctx, cancel: cancel, done: make(chan struct{}), notify: make(chan struct{}, 1), touch: make(chan struct{}, 1), changed: make(chan struct{}), assets: make(map[string]Asset), request: req}
			ss.value = DiscSession{ID: ss.id, TitleID: req.TitleID, Format: req.FormatHint}
			if s.opts.Logger != nil {
				ss.log = s.opts.Logger.With("disc_session", ss.id, "title_id", req.TitleID)
			}
			s.wg.Add(1)
			s.sessions[ss.id] = ss
			s.mu.Unlock()
			return ss, nil, nil
		}
		s.mu.Unlock()
		for _, ss := range previous {
			if ss.ctx.Err() == nil {
				ss.setState(DiscState{Mode: Ended, Reason: "superseded", Message: "this disc was opened again on the same device"})
			}
		}
		// Wait like DELETE does, so the engine, binding and playback workers
		// are released before the replacement counts against the caps.
		for _, ss := range previous {
			select {
			case <-ss.done:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
	}
}

func (s *Service) abandon(ss *session) {
	ss.cancel()
	s.mu.Lock()
	delete(s.sessions, ss.id)
	s.mu.Unlock()
	close(ss.done)
	s.wg.Done()
}

func operation(ctx, lifetime context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(lifetime, cancel)
	if lifetime.Err() != nil {
		cancel()
	}
	return ctx, func() { stop(); cancel() }
}

func (s *Service) run(ss *session) {
	defer s.wg.Done()
	defer close(ss.done)
	defer func() {
		if s.ctx.Err() != nil {
			ss.setState(shutdownState())
		}
		ss.cancel()
		ss.mu.Lock()
		ss.closeEngine()
		ss.mu.Unlock()
		if ss.cleanup != nil {
			ss.cleanup()
		}
		value, _ := ss.snapshot()
		s.mu.Lock()
		delete(s.sessions, ss.id)
		if !ss.discardFinal && s.ctx.Err() == nil {
			switch value.State.Reason {
			case "closed", "superseded", idleTimeoutReason:
			default:
				if value.State.Mode == Ended {
					s.keepFinal(ss.owner, value)
				}
			}
		}
		s.mu.Unlock()
	}()
	if err := s.prepareInBackground(ss); err != nil {
		if ss.ctx.Err() != nil {
			return
		}
		ss.setPreparationResult(DiscState{Mode: Ended, Reason: "error", Message: err.Error(), PreparationError: err})
		return
	}
	timer := time.NewTimer(s.opts.Idle)
	defer timer.Stop()
	for ss.ctx.Err() == nil {
		select {
		case <-ss.ctx.Done():
			return
		case <-timer.C:
			select {
			case <-ss.touch:
				timer.Reset(s.opts.Idle)
			default:
				ss.setState(DiscState{Mode: Ended, Reason: idleTimeoutReason, Message: "The disc menu session timed out. Reopen the disc menu to continue."})
				return
			}
		case <-ss.touch:
			timer.Reset(s.opts.Idle)
		case <-ss.notify:
			ss.mu.Lock()
			value, _ := ss.snapshot()
			if e, ok := ss.engine.(Advancer); ok && ss.ctx.Err() == nil && value.State.Mode != Ended {
				ctx, cancel := context.WithTimeout(ss.ctx, 90*time.Second)
				state, err := runDiscEngine(func() (DiscState, error) { return e.Advance(ctx) })
				if err != nil {
					state, err = s.handleBDJTransfer(ctx, ss, err)
				}
				cancel()
				if err != nil {
					if ss.log != nil {
						ss.log.Warn("disc navigation failed", "error", err)
					}
					state = DiscState{Mode: Ended, Reason: "error"}
				}
				ss.setState(state)
			}
			ss.mu.Unlock()
		}
	}
}

func (s *Service) prepareInBackground(ss *session) error {
	done := make(chan error, 1)
	go func() { done <- s.prepare(ss) }()
	// The setting is dynamic. Polling is intentionally confined to the short
	// preparation window so disabling disc menus promptly cancels cold source
	// opens without adding a permanent goroutine per live session.
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ss.ctx.Done():
			return <-done
		case <-ticker.C:
			if s.opts.Enabled != nil && !s.opts.Enabled() {
				ss.cancel()
				return <-done
			}
		}
	}
}

func (s *Service) prepare(ss *session) (err error) {
	defer func() {
		if value := recover(); value != nil {
			log := ss.log
			if log == nil {
				log = slog.Default()
			}
			log.Error("disc preparation panic", "panic", value, "stack", string(debug.Stack()))
			err = errors.New("The disc menu session ended. Reopen the disc menu to continue.")
		}
	}()
	op, cancel := operation(ss.operation, ss.ctx)
	defer cancel()
	op = withPreparationProgress(op, func(hint string, progress *float64) {
		ss.updatePreparation(hint, progress)
	})
	b, err := ss.bind(op, ss.ctx)
	s.installBinding(ss, b)
	if err != nil {
		return err
	}
	ss.mounted = Disc{
		Format: b.Format, Request: ss.request, Source: b.Source, Context: ss.ctx, Logger: ss.log,
		Notify:    func() { signal(ss.notify) },
		Asset:     func(contentType string, data []byte) (string, error) { return s.addAsset(ss, contentType, data) },
		Stream:    func(h http.Handler) (string, error) { return s.mountStream(ss, h) },
		Playback:  b.Playback,
		MenuStill: b.MenuStill,
	}
	state, err := s.startMounted(op, ss)
	if err != nil {
		var transfer *BDJTransferError
		if errors.As(err, &transfer) {
			state, err = s.handleBDJTransfer(op, ss, err)
		} else {
			state, err = s.retryMounted(op, ss, err)
		}
	}
	if err != nil {
		return err
	}
	if err := op.Err(); err != nil {
		return err
	}
	if state.Mode == "" {
		return ErrInvalid
	}
	ss.setPreparationResult(state)
	return nil
}

func (ss *session) setPreparationResult(state DiscState) {
	format := ss.mounted.Format
	if errors.Is(state.PreparationError, ErrNeedsBDJ) {
		format = BDJ
	}
	if format != "" {
		ss.stateMu.Lock()
		ss.value.Format = format
		ss.stateMu.Unlock()
	}
	ss.setState(state)
}

func (s *Service) installBinding(ss *session, b Binding) {
	ss.binding = b
	ss.cleanup = b.Close
	ss.position = b.Position
	ss.assetsMu.Lock()
	ss.mediaAccess = b.MediaAccess
	ss.assetsMu.Unlock()
}

func (s *Service) startMounted(ctx context.Context, ss *session) (DiscState, error) {
	if check := ss.binding.AuthorizeBDJ; ss.mounted.Format == BDJ && check != nil {
		if err := check(); err != nil {
			return DiscState{}, err
		}
	}
	unavailable := ErrUnsupported
	if ss.mounted.Format == BDJ {
		unavailable = ErrNeedsBDJ
	}
	factory := s.opts.Factories[ss.mounted.Format]
	if factory == nil {
		return DiscState{}, unavailable
	}
	engine := factory()
	if engine == nil {
		return DiscState{}, unavailable
	}
	if available, ok := engine.(FeatureAvailability); ok && !available.DiscMenuAvailable() {
		_ = engine.Close()
		return DiscState{}, unavailable
	}
	ss.engine = engine
	return runDiscEngine(func() (DiscState, error) { return engine.Start(ctx, ss.mounted) })
}

func (s *Service) handleBDJTransfer(ctx context.Context, ss *session, cause error) (DiscState, error) {
	var transfer *BDJTransferError
	if !errors.As(cause, &transfer) {
		return DiscState{}, cause
	}
	if ss.binding.RequiresBDJ != nil {
		ss.binding.RequiresBDJ()
	}
	var policyErr error
	if check := ss.binding.AuthorizeBDJ; check != nil {
		policyErr = check()
	}
	bdjAvailable := false
	if policyErr != nil {
		cause = policyErr
	} else if factory := s.opts.Factories[BDJ]; factory != nil {
		engine := factory()
		if engine != nil {
			if available, ok := engine.(FeatureAvailability); !ok || available.DiscMenuAvailable() {
				bdjAvailable = true
				ss.closeEngine()
				ss.engine = engine
				title := transfer.Title
				ss.mounted.Format = BDJ
				ss.mounted.Request.StartTitle = &title
				state, err := runDiscEngine(func() (DiscState, error) { return engine.Start(ctx, ss.mounted) })
				if err == nil {
					ss.stateMu.Lock()
					ss.value.Format = BDJ
					ss.stateMu.Unlock()
				}
				if err == nil {
					return state, nil
				}
				cause = err
			} else {
				_ = engine.Close()
			}
		}
	}
	state, err := s.retryMounted(ctx, ss, cause)
	if err == nil {
		return state, nil
	}
	if policyErr != nil {
		return DiscState{Mode: Ended, Reason: "error", Message: policyErr.Error(), PreparationError: policyErr}, nil
	}
	if bdjAvailable {
		return DiscState{}, err
	}
	return DiscState{
		Mode: Ended, Reason: "error", Message: "this disc needs Blu-ray Java menus",
		PreparationError: ErrNeedsBDJ,
	}, nil
}

// retryMounted advances only through the bounded authored-disc chain supplied
// for automatic selection. Explicit versions have no Retry callback, and the
// broker caps the chain independently, so this can never fall back to ordinary
// video or loop over an unbounded candidate set.
func (s *Service) retryMounted(ctx context.Context, ss *session, cause error) (DiscState, error) {
	for retry := ss.binding.Retry; retry != nil; retry = ss.binding.Retry {
		b, err := retry(ctx, ss.ctx)
		if err != nil {
			return DiscState{}, errors.Join(cause, err)
		}
		ss.closeEngine()
		if ss.cleanup != nil {
			ss.cleanup()
		}
		s.installBinding(ss, b)
		ss.mounted.Format = b.Format
		ss.mounted.Request.StartTitle = nil
		ss.mounted.Source = b.Source
		ss.mounted.Playback = b.Playback
		ss.mounted.MenuStill = b.MenuStill
		state, startErr := s.startMounted(ctx, ss)
		if startErr != nil {
			cause = errors.Join(cause, startErr)
			continue
		}
		ss.stateMu.Lock()
		ss.value.Format = b.Format
		ss.stateMu.Unlock()
		return state, nil
	}
	return DiscState{}, cause
}

func (ss *session) updatePreparation(hint string, progress *float64) {
	value, _ := ss.snapshot()
	if !value.State.Preparing {
		return
	}
	state := value.State
	state.ProgressHint = hint
	state.Progress = progress
	ss.setState(state)
}

func (ss *session) closeEngine() {
	if ss.engine != nil {
		_ = ss.engine.Close()
		ss.engine = nil
	}
	// The stream belongs to the engine. A new candidate must be able to
	// mount its own handler even if the previous engine failed after mounting.
	ss.assetsMu.Lock()
	ss.stream = nil
	ss.assetsMu.Unlock()
}

func (ss *session) setState(state DiscState) {
	ss.stateMu.Lock()
	defer ss.stateMu.Unlock()
	if state.Mode != "" && state.Mode != Ended && !state.Preparing && ss.value.Format != BDJ {
		state.NavigationReady = true
	}
	if state.Mode == "" || ss.value.State.Mode == Ended || reflect.DeepEqual(ss.value.State, state) {
		return
	}
	if state.Mode == Ended {
		if state.Reason == "" {
			state.Reason = "error"
		}
		if state.Message == "" {
			state.Message = "The disc menu session ended. Reopen the disc menu to continue."
		}
		// Terminal replies carry no media backed by the session lifetime.
		state = DiscState{Mode: Ended, Reason: state.Reason, Message: state.Message,
			Error: state.Error, PreparationError: state.PreparationError}
		ss.cancel()
	}
	if scene := state.Scene; scene != nil && (scene.Layers == nil || scene.Buttons == nil) {
		copy := *scene
		if copy.Layers == nil {
			copy.Layers = []MenuLayer{}
		}
		if copy.Buttons == nil {
			copy.Buttons = []MenuButton{}
		}
		state.Scene = &copy
		if reflect.DeepEqual(ss.value.State, state) {
			return
		}
	}
	ss.value.Revision++
	ss.value.State = state
	ss.value.Title = state.Title
	if ss.log != nil {
		ss.log.Debug("disc state revision published", "format", ss.value.Format, "revision", ss.value.Revision, "mode", state.Mode, "reason", state.Reason)
	}
	close(ss.changed)
	ss.changed = make(chan struct{})
}

func (ss *session) snapshot() (DiscSession, <-chan struct{}) {
	ss.stateMu.Lock()
	defer ss.stateMu.Unlock()
	return ss.value, ss.changed
}

// keepFinal runs under Service.mu. Polling never extends the fixed lifetime,
// and the cache uses at most one snapshot per configured capacity slot.
func (s *Service) keepFinal(owner Owner, value DiscSession) {
	now := time.Now()
	var oldestID string
	var oldest time.Time
	for id, final := range s.final {
		if !now.Before(final.expires) {
			delete(s.final, id)
		} else if oldestID == "" || final.expires.Before(oldest) {
			oldestID, oldest = id, final.expires
		}
	}
	if len(s.final) >= s.opts.MaxSessions {
		delete(s.final, oldestID)
	}
	s.final[value.ID] = finalSession{owner: owner, value: value, expires: now.Add(s.opts.Idle)}
}

func (s *Service) lookup(owner Owner, id string) (*session, error) {
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if ss == nil || ss.owner != owner || ss.ctx.Err() != nil {
		return nil, ErrNotFound
	}
	return ss, nil
}

func (s *Service) lookupPoll(owner Owner, id string) (*session, DiscSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss := s.sessions[id]; ss != nil && ss.owner == owner {
		return ss, DiscSession{}
	}
	if final, ok := s.final[id]; ok {
		if !time.Now().Before(final.expires) {
			delete(s.final, id)
		} else if final.owner == owner {
			return nil, final.value
		}
	}
	return nil, DiscSession{}
}

func (s *Service) Title(owner Owner, id string) (string, error) {
	ss, value := s.lookupPoll(owner, id)
	if ss != nil {
		value, _ = ss.snapshot()
	}
	if value.ID == "" || value.State.Reason == idleTimeoutReason {
		return "", ErrNotFound
	}
	return value.TitleID, nil
}

func (s *Service) Poll(ctx context.Context, owner Owner, id string, after *uint64) (DiscSession, error) {
	ss, final := s.lookupPoll(owner, id)
	if ss == nil {
		if final.ID == "" {
			return DiscSession{}, ErrNotFound
		}
		return final, nil
	}
	signal(ss.touch)
	wait := s.opts.Poll
	if value, _ := ss.snapshot(); value.State.Preparing {
		// Return the current scene while a provider is still opening the disc.
		// A new revision still wakes this request immediately.
		wait = min(wait, 3*time.Second)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	timedOut := false
	for {
		if s.ctx.Err() != nil {
			ss.setState(shutdownState())
		}
		canceled := ss.ctx.Err() != nil
		value, changed := ss.snapshot()
		if value.State.Mode == Ended {
			// Idle expiry is visible as soon as the worker publishes it.
			// The session still holds its capacity slot during cleanup.
			if value.State.Reason == idleTimeoutReason {
				return DiscSession{}, ErrNotFound
			}
			select {
			case <-ss.done:
				return value, nil
			case <-ctx.Done():
				return DiscSession{}, ctx.Err()
			}
		}
		if canceled {
			return DiscSession{}, ErrNotFound
		}
		if timedOut || after == nil || value.Revision > *after {
			return value, nil
		}
		finishWait := perftrace.StartIntentionalWait(ctx)
		select {
		case <-changed:
		case <-ctx.Done():
			finishWait()
			return DiscSession{}, ctx.Err()
		case <-ss.ctx.Done():
		case <-timer.C:
			timedOut = true
		}
		finishWait()
	}
}

func (s *Service) Input(ctx context.Context, owner Owner, id string, input DiscInput) (DiscSession, error) {
	ss, err := s.lookup(owner, id)
	if err != nil {
		return DiscSession{}, err
	}
	value, err := s.input(ctx, ss, input)
	if value.State.Mode == Ended {
		select {
		case <-ss.done:
		case <-ctx.Done():
			return DiscSession{}, ctx.Err()
		}
	}
	return value, err
}

func (s *Service) input(ctx context.Context, ss *session, input DiscInput) (DiscSession, error) {
	if ss.log != nil {
		ss.log.DebugContext(ctx, "disc input received", "revision", input.Revision)
	}
	signal(ss.touch)
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.ctx.Err() != nil {
		return DiscSession{}, ErrNotFound
	}
	value, _ := ss.snapshot()
	if value.State.Preparing {
		if input.Revision != value.Revision || !input.valid() {
			return DiscSession{}, ErrInvalid
		}
		if value.Format == BDJ {
			return DiscSession{}, NavigationNotReady{}
		}
		return value, nil
	}
	if input.Revision < value.Revision {
		return DiscSession{}, StaleRevision{value}
	}
	if input.Revision != value.Revision || !input.valid() {
		return DiscSession{}, ErrInvalid
	}
	if value.State.Mode == Ended {
		return value, nil
	}
	if value.Format == BDJ && !value.State.NavigationReady {
		return DiscSession{}, NavigationNotReady{}
	}
	if input.Action == "key" {
		input.PositionSeconds = nil
		if ss.position != nil && value.State.Mode == Play {
			input.PositionSeconds = ss.position()
		}
	}
	op, cancel := operation(ctx, ss.ctx)
	defer cancel()
	if err := op.Err(); err != nil {
		return DiscSession{}, err
	}
	state, err := runDiscEngine(func() (DiscState, error) { return ss.engine.Input(op, input) })
	if err != nil {
		state, err = s.handleBDJTransfer(op, ss, err)
		if err != nil {
			return DiscSession{}, err
		}
	}
	ss.setState(state)
	value, _ = ss.snapshot()
	return value, nil
}

// Delete cancels an owned session and waits for its resources and capacity slot to be released.
// A canceled caller stops waiting; the worker still completes teardown.
func (s *Service) Delete(ctx context.Context, owner Owner, id string) {
	s.mu.Lock()
	if final, ok := s.final[id]; ok && final.owner == owner {
		delete(s.final, id)
	}
	ss := s.sessions[id]
	if ss == nil || ss.owner != owner {
		s.mu.Unlock()
		return
	}
	ss.discardFinal = true
	s.mu.Unlock()
	ss.setState(DiscState{Mode: Ended, Reason: "closed", Message: "The disc menu session was closed."})
	select {
	case <-ss.done:
	case <-ctx.Done():
	}
}

func (in DiscInput) valid() bool {
	switch in.Action {
	case "select", "activate":
		return in.Button != ""
	case "key":
		switch in.Key {
		case "up", "down", "left", "right", "ok", "back", "topMenu", "popupMenu", "red", "green", "yellow", "blue", "play", "pause", "stop", "next", "previous":
			return true
		}
		return len(in.Key) == 6 && strings.HasPrefix(string(in.Key), "digit") && in.Key[5] >= '0' && in.Key[5] <= '9'
	case "pointer":
		return (in.Kind == "move" || in.Kind == "press") && in.X != nil && in.Y != nil && *in.X >= 0 && *in.X <= 1 && *in.Y >= 0 && *in.Y <= 1
	case "playback":
		_, hasPosition := in.PlaybackPosition()
		return (in.Event == "ended" || in.Event == "stopped") && hasPosition
	}
	return false
}

func (s *Service) signature(sessionID, name string) string {
	h := hmac.New(sha256.New, s.key[:])
	h.Write([]byte(sessionID + "/" + name))
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Service) addAsset(ss *session, contentType string, data []byte) (string, error) {
	// Restrict the session capability to passive image and sound formats.
	switch contentType {
	case "image/png", "image/jpeg", "image/webp", "audio/wav", "audio/x-wav", "audio/mpeg", "audio/aac", "audio/ogg", "audio/flac":
	default:
		return "", ErrInvalid
	}
	digest := sha256.New()
	digest.Write([]byte(contentType + "\x00"))
	digest.Write(data)
	name := hex.EncodeToString(digest.Sum(nil))
	ss.assetsMu.Lock()
	defer ss.assetsMu.Unlock()
	if _, exists := ss.assets[name]; !exists {
		if len(ss.assets) >= 256 || len(data) == 0 || len(data) > 32<<20-ss.assetBytes {
			return "", ErrCapacity
		}
		ss.assets[name] = Asset{ContentType: contentType, Data: slices.Clone(data)}
		ss.assetBytes += len(data)
	}
	return fmt.Sprintf("/vela/v0/disc-sessions/%s/assets/%s?sig=%s", ss.id, name, s.signature(ss.id, name)), nil
}

func (s *Service) Asset(ctx context.Context, id, name, sig string) (Asset, error) {
	if !hmac.Equal([]byte(sig), []byte(s.signature(id, name))) {
		return Asset{}, ErrNotFound
	}
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if ss == nil || ss.ctx.Err() != nil {
		return Asset{}, ErrNotFound
	}
	ss.assetsMu.Lock()
	a, ok := ss.assets[name]
	check := ss.mediaAccess
	ss.assetsMu.Unlock()
	if !ok || (check != nil && check(ctx) != nil) || ss.ctx.Err() != nil {
		return Asset{}, ErrNotFound
	}
	return a, nil
}

func (s *Service) mountStream(ss *session, h http.Handler) (string, error) {
	ss.assetsMu.Lock()
	defer ss.assetsMu.Unlock()
	if h == nil || ss.stream != nil || ss.ctx.Err() != nil {
		return "", ErrInvalid
	}
	ss.stream = h
	return fmt.Sprintf("/sessions/media/%s/%s/disc/", ss.id, s.signature(ss.id, "stream")), nil
}

// HasSession identifies the route owner before Stream checks the grant and access.
func (s *Service) HasSession(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id] != nil
}

func (s *Service) Stream(ctx context.Context, id, sig string) (http.Handler, string, error) {
	if !hmac.Equal([]byte(sig), []byte(s.signature(id, "stream"))) {
		return nil, "", ErrNotFound
	}
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if ss == nil || ss.ctx.Err() != nil {
		return nil, "", ErrNotFound
	}
	ss.assetsMu.Lock()
	h, check := ss.stream, ss.mediaAccess
	ss.assetsMu.Unlock()
	if h == nil || (check != nil && check(ctx) != nil) || ss.ctx.Err() != nil {
		return nil, "", ErrNotFound
	}
	return h, ss.request.ClientID, nil
}

// runDiscEngine contains parser panics at the session boundary.
func runDiscEngine(run func() (DiscState, error)) (state DiscState, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("The disc menu session ended. Reopen the disc menu to continue.")
		}
	}()
	return run()
}
