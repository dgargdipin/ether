package disc

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type sessionTestEngine struct {
	inputStarted chan struct{}
	inputRelease chan struct{}
	started      chan Disc
	closed       chan struct{}
	advance      sync.Once
}

type featureTestEngine struct{ available bool }

type transferTestEngine struct{}

func (*transferTestEngine) Start(context.Context, Disc) (DiscState, error) {
	return DiscState{Mode: Scene, Scene: &MenuScene{ID: "hdmv-menu"}}, nil
}
func (*transferTestEngine) Input(context.Context, DiscInput) (DiscState, error) {
	return DiscState{}, &BDJTransferError{Title: 21, Object: "00000"}
}
func (*transferTestEngine) Close() error { return nil }

type startCaptureEngine struct {
	available bool
	started   chan Disc
	startErr  error
}

func (e *startCaptureEngine) Start(_ context.Context, d Disc) (DiscState, error) {
	if e.started != nil {
		e.started <- d
	}
	if e.startErr != nil {
		return DiscState{}, e.startErr
	}
	return DiscState{Mode: Stream, Stream: &DiscStream{}}, nil
}
func (*startCaptureEngine) Input(context.Context, DiscInput) (DiscState, error) {
	return DiscState{}, nil
}
func (*startCaptureEngine) Close() error              { return nil }
func (e *startCaptureEngine) DiscMenuAvailable() bool { return e.available }

func (*featureTestEngine) Start(context.Context, Disc) (DiscState, error) {
	return DiscState{Mode: Scene, Scene: &MenuScene{ID: "menu"}}, nil
}
func (*featureTestEngine) Input(context.Context, DiscInput) (DiscState, error) {
	return DiscState{}, nil
}
func (*featureTestEngine) Close() error              { return nil }
func (e *featureTestEngine) DiscMenuAvailable() bool { return e.available }

func TestDiscFeatureKeepsBuiltInMenusWhenBDJIsUnavailable(t *testing.T) {
	javaAvailable := false
	s := NewService(t.Context(), ServiceOptions{Factories: map[DiscFormat]Factory{
		DVD:  func() Engine { return &featureTestEngine{available: true} },
		HDMV: func() Engine { return &featureTestEngine{available: true} },
		BDJ:  func() Engine { return &featureTestEngine{available: javaAvailable} },
	}})
	t.Cleanup(s.Close)
	if feature := s.Feature(); !feature.Available || len(feature.Formats) != 2 || feature.Formats[0] != DVD || feature.Formats[1] != HDMV {
		t.Fatalf("feature without Java runtime = %+v", feature)
	}
	javaAvailable = true
	if feature := s.Feature(); len(feature.Formats) != 3 || feature.Formats[0] != BDJ || feature.Formats[1] != DVD || feature.Formats[2] != HDMV {
		t.Fatalf("feature with Java runtime = %+v", feature)
	}
}

func TestDiscFeatureAndAdmissionAgreeOnFormatAvailability(t *testing.T) {
	javaAvailable := false
	s := NewService(t.Context(), ServiceOptions{Factories: map[DiscFormat]Factory{
		DVD: func() Engine { return &featureTestEngine{available: true} },
		BDJ: func() Engine { return &featureTestEngine{available: javaAvailable} },
	}})
	t.Cleanup(s.Close)
	req := DiscSessionRequest{TitleID: "movie", Start: "firstPlay", FormatHint: DVD, Viewport: Viewport{Width: 1920, Height: 1080}}
	bind := func(context.Context, context.Context) (Binding, error) { return Binding{Format: BDJ}, nil }
	if feature := s.Feature(); !slices.Equal(feature.Formats, []DiscFormat{DVD}) {
		t.Fatalf("feature = %+v", feature)
	}
	owner := Owner{Viewer: 1}
	first, err := s.Create(t.Context(), owner, req, bind)
	if err != nil {
		t.Fatal(err)
	}
	failed, err := s.Poll(t.Context(), owner, first.ID, &first.Revision)
	if err != nil || failed.Format != BDJ || !errors.Is(failed.State.PreparationError, ErrNeedsBDJ) {
		t.Fatalf("unadvertised BD-J admission = %+v, %v", failed, err)
	}
	javaAvailable = true
	if feature := s.Feature(); !slices.Equal(feature.Formats, []DiscFormat{BDJ, DVD}) {
		t.Fatalf("feature = %+v", feature)
	}
	if _, err := s.Create(t.Context(), owner, req, bind); err != nil {
		t.Fatalf("advertised BD-J admission = %v", err)
	}
}

func TestDiscFeatureAndCreateFollowGlobalSwitch(t *testing.T) {
	enabled := true
	bound := false
	s := NewService(t.Context(), ServiceOptions{
		Enabled: func() bool { return enabled },
		Factories: map[DiscFormat]Factory{
			DVD: func() Engine { return &featureTestEngine{available: true} },
		},
	})
	t.Cleanup(s.Close)
	if feature := s.Feature(); !feature.Available || !slices.Equal(feature.Formats, []DiscFormat{DVD}) {
		t.Fatalf("enabled feature = %+v", feature)
	}
	enabled = false
	if feature := s.Feature(); feature.Available || feature.Reason != "disabled" || len(feature.Formats) != 0 {
		t.Fatalf("disabled feature = %+v", feature)
	}
	_, err := s.Create(t.Context(), Owner{Viewer: 1, Grant: "grant"}, DiscSessionRequest{
		TitleID: "movie", Start: "topMenu", Viewport: Viewport{Width: 720, Height: 480},
	}, func(context.Context, context.Context) (Binding, error) {
		bound = true
		return Binding{Format: DVD}, nil
	})
	if !errors.Is(err, ErrUnsupported) || bound {
		t.Fatalf("disabled create = %v, bound = %v", err, bound)
	}
}

func TestHDMVTransferHandsSessionToAvailableBDJEngine(t *testing.T) {
	started := make(chan Disc, 1)
	s := NewService(t.Context(), ServiceOptions{Factories: map[DiscFormat]Factory{
		HDMV: func() Engine { return &transferTestEngine{} },
		BDJ:  func() Engine { return &startCaptureEngine{available: true, started: started} },
	}})
	t.Cleanup(s.Close)
	owner := Owner{Viewer: 1}
	created, err := s.Create(t.Context(), owner, DiscSessionRequest{
		TitleID: "movie", Start: "firstPlay", Viewport: Viewport{Width: 1920, Height: 1080},
	}, func(context.Context, context.Context) (Binding, error) { return Binding{Format: HDMV}, nil })
	if err != nil {
		t.Fatal(err)
	}
	ready, err := s.Poll(t.Context(), owner, created.ID, &created.Revision)
	if err != nil || ready.State.Mode != Scene {
		t.Fatalf("ready = %+v, %v", ready, err)
	}
	got, err := s.Input(t.Context(), owner, created.ID, DiscInput{
		IdempotencyKey: "jump", Revision: ready.Revision, Action: "activate", Button: "play",
	})
	if err != nil || got.Format != BDJ || got.State.Mode != Stream {
		t.Fatalf("handoff = %+v, %v", got, err)
	}
	d := <-started
	if d.Request.StartTitle == nil || *d.Request.StartTitle != 21 || d.Format != BDJ {
		t.Fatalf("BD-J start = %+v", d)
	}
}

func TestHDMVTransferUnavailableEndsClearlyAndMarksCandidate(t *testing.T) {
	marked := false
	s := NewService(t.Context(), ServiceOptions{Factories: map[DiscFormat]Factory{
		HDMV: func() Engine { return &transferTestEngine{} },
		BDJ:  func() Engine { return &startCaptureEngine{available: false} },
	}})
	t.Cleanup(s.Close)
	owner := Owner{Viewer: 1}
	created, err := s.Create(t.Context(), owner, DiscSessionRequest{
		TitleID: "movie", Start: "firstPlay", Viewport: Viewport{Width: 1920, Height: 1080},
	}, func(context.Context, context.Context) (Binding, error) {
		return Binding{Format: HDMV, RequiresBDJ: func() { marked = true }}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ready, _ := s.Poll(t.Context(), owner, created.ID, &created.Revision)
	got, err := s.Input(t.Context(), owner, created.ID, DiscInput{
		IdempotencyKey: "jump", Revision: ready.Revision, Action: "activate", Button: "play",
	})
	if err != nil || got.State.Mode != Ended || !errors.Is(got.State.PreparationError, ErrNeedsBDJ) || !marked {
		t.Fatalf("unavailable transfer = %+v, marked=%v, err=%v", got, marked, err)
	}
}

func TestHDMVTransferChecksJavaPolicyBeforeStartingEngine(t *testing.T) {
	encodeOff := errors.New("video encoding is off for this viewer")
	s := NewService(t.Context(), ServiceOptions{Factories: map[DiscFormat]Factory{
		HDMV: func() Engine { return &transferTestEngine{} },
		BDJ: func() Engine {
			t.Error("denied transfer must not instantiate the Java engine")
			return &startCaptureEngine{available: true}
		},
	}})
	t.Cleanup(s.Close)
	owner := Owner{Viewer: 1}
	created, err := s.Create(t.Context(), owner, DiscSessionRequest{
		TitleID: "movie", Start: "firstPlay", Viewport: Viewport{Width: 1920, Height: 1080},
	}, func(context.Context, context.Context) (Binding, error) {
		return Binding{Format: HDMV, AuthorizeBDJ: func() error { return encodeOff }}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ready, err := s.Poll(t.Context(), owner, created.ID, &created.Revision)
	if err != nil || ready.State.Mode != Scene {
		t.Fatalf("ready = %+v, %v", ready, err)
	}
	got, err := s.Input(t.Context(), owner, created.ID, DiscInput{
		IdempotencyKey: "jump", Revision: ready.Revision, Action: "activate", Button: "play",
	})
	if err != nil || got.Format != HDMV || got.State.Mode != Ended || !errors.Is(got.State.PreparationError, encodeOff) {
		t.Fatalf("denied transfer = %+v, %v", got, err)
	}
}

func TestHDMVTransferRetriesNextAutomaticDiscCandidate(t *testing.T) {
	marked, retried := false, false
	s := NewService(t.Context(), ServiceOptions{Factories: map[DiscFormat]Factory{
		HDMV: func() Engine { return &transferTestEngine{} },
		DVD:  func() Engine { return &featureTestEngine{available: true} },
	}})
	t.Cleanup(s.Close)
	owner := Owner{Viewer: 1}
	created, err := s.Create(t.Context(), owner, DiscSessionRequest{
		TitleID: "movie", Start: "firstPlay", Viewport: Viewport{Width: 1920, Height: 1080},
	}, func(context.Context, context.Context) (Binding, error) {
		return Binding{
			Format: HDMV, RequiresBDJ: func() { marked = true },
			Retry: func(context.Context, context.Context) (Binding, error) {
				retried = true
				return Binding{Format: DVD}, nil
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ready, _ := s.Poll(t.Context(), owner, created.ID, &created.Revision)
	got, err := s.Input(t.Context(), owner, created.ID, DiscInput{
		IdempotencyKey: "jump", Revision: ready.Revision, Action: "activate", Button: "play",
	})
	if err != nil || got.Format != DVD || got.State.Mode != Scene || !marked || !retried {
		t.Fatalf("retry = %+v, marked=%v retried=%v err=%v", got, marked, retried, err)
	}
}

func TestAutomaticMixedBDJStartFailureRetriesDVD(t *testing.T) {
	retried := false
	s := NewService(t.Context(), ServiceOptions{Factories: map[DiscFormat]Factory{
		BDJ: func() Engine {
			return &startCaptureEngine{available: true, startErr: errors.New("BD-J startup failed")}
		},
		DVD: func() Engine { return &featureTestEngine{available: true} },
	}})
	t.Cleanup(s.Close)
	owner := Owner{Viewer: 1}
	created, err := s.Create(t.Context(), owner, DiscSessionRequest{
		TitleID: "movie", Start: "firstPlay", Viewport: Viewport{Width: 1920, Height: 1080},
	}, func(context.Context, context.Context) (Binding, error) {
		return Binding{
			Format: BDJ,
			Retry: func(context.Context, context.Context) (Binding, error) {
				retried = true
				return Binding{Format: DVD}, nil
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ready, err := s.Poll(t.Context(), owner, created.ID, &created.Revision)
	if err != nil || ready.Format != DVD || ready.State.Mode != Scene || !retried {
		t.Fatalf("automatic retry = %+v, retried=%v err=%v", ready, retried, err)
	}
}

func (e *sessionTestEngine) Start(_ context.Context, d Disc) (DiscState, error) {
	e.started <- d
	return DiscState{Mode: Scene, Scene: &MenuScene{ID: "initial"}}, nil
}
func (e *sessionTestEngine) Input(ctx context.Context, _ DiscInput) (DiscState, error) {
	if e.inputStarted != nil {
		close(e.inputStarted)
		select {
		case <-e.inputRelease:
		case <-ctx.Done():
			return DiscState{}, ctx.Err()
		}
	}
	return DiscState{}, nil
}
func (e *sessionTestEngine) Advance(context.Context) (DiscState, error) {
	var state DiscState
	e.advance.Do(func() { state = DiscState{Mode: Scene, Scene: &MenuScene{ID: "advanced"}} })
	return state, nil
}
func (e *sessionTestEngine) Close() error { close(e.closed); return nil }

func TestDiscDeleteWaitsForCapacityRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewService(t.Context(), ServiceOptions{MaxPerViewer: 1, Factories: map[DiscFormat]Factory{
			DVD: func() Engine {
				return &sessionTestEngine{started: make(chan Disc, 1), closed: make(chan struct{})}
			},
		}})
		t.Cleanup(s.Close)
		owner := Owner{Viewer: 1, Grant: "grant"}
		req := DiscSessionRequest{TitleID: "dvd", Start: "topMenu", Viewport: Viewport{Width: 720, Height: 480}}
		release := make(chan struct{})
		bind := func(context.Context, context.Context) (Binding, error) {
			return Binding{Format: DVD, Close: func() { <-release }}, nil
		}
		first, err := s.Create(t.Context(), owner, req, bind)
		if err != nil {
			t.Fatal(err)
		}
		deleted := make(chan struct{})
		go func() {
			s.Delete(t.Context(), owner, first.ID)
			close(deleted)
		}()
		synctest.Wait()
		select {
		case <-deleted:
			t.Error("Delete returned before binding cleanup finished")
		default:
		}
		if _, err := s.Create(t.Context(), Owner{Viewer: 1, Grant: "other-device"}, req, bind); !errors.Is(err, ErrCapacity) {
			t.Errorf("create while binding is closing: got %v, want ErrCapacity", err)
		}
		close(release)
		<-deleted
		if _, err := s.Create(t.Context(), owner, req, bind); err != nil {
			t.Fatalf("create after Delete returned: %v", err)
		}
	})
}

func TestDiscServiceIdleCapacityAndAsyncRevision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewService(t.Context(), ServiceOptions{
			MaxPerViewer: 1, MaxSessions: 2, Idle: time.Second,
			Factories: map[DiscFormat]Factory{DVD: func() Engine {
				return &sessionTestEngine{started: make(chan Disc, 1), closed: make(chan struct{})}
			}},
		})
		t.Cleanup(s.Close)
		req := DiscSessionRequest{TitleID: "dvd", Start: "topMenu", Viewport: Viewport{Width: 720, Height: 480}}
		releaseBinding := make(chan struct{})
		bind := func(context.Context, context.Context) (Binding, error) {
			return Binding{Format: DVD, Close: func() {
				select {
				case <-releaseBinding:
				case <-t.Context().Done():
				}
			}}, nil
		}
		owner := Owner{Viewer: 1, Grant: "a"}
		initial, err := s.Create(t.Context(), owner, req, bind)
		if err != nil || initial.Revision != 1 || !initial.State.Preparing {
			t.Fatalf("create: %v, %v", initial, err)
		}
		if _, err := s.Create(t.Context(), Owner{Viewer: 1, Grant: "b"}, req, bind); !errors.Is(err, ErrCapacity) {
			t.Fatalf("second login evaded viewer limit: %v", err)
		}
		if _, err := s.Create(t.Context(), Owner{Viewer: 2, Grant: "c"}, req, bind); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Create(t.Context(), Owner{Viewer: 3, Grant: "d"}, req, bind); !errors.Is(err, ErrCapacity) {
			t.Fatalf("server limit: %v", err)
		}
		ready, err := s.Poll(t.Context(), owner, initial.ID, &initial.Revision)
		if err != nil || ready.Revision != 2 || ready.State.Preparing || ready.State.Scene.ID != "initial" {
			t.Fatalf("ready: %v, %v", ready, err)
		}
		unchanged, err := s.Input(t.Context(), owner, initial.ID, DiscInput{Revision: ready.Revision, Action: "key", Key: "right"})
		if err != nil || unchanged.Revision != ready.Revision {
			t.Fatalf("no-op input: %v, %v", unchanged, err)
		}
		ss, err := s.lookup(owner, initial.ID)
		if err != nil {
			t.Fatal(err)
		}
		ss.mu.Lock()
		initialEngine := ss.engine.(*sessionTestEngine)
		ss.mu.Unlock()
		(<-initialEngine.started).Notify()
		advanced, err := s.Poll(t.Context(), owner, initial.ID, &ready.Revision)
		if err != nil || advanced.Revision != 3 || advanced.State.Scene == nil || advanced.State.Scene.ID != "advanced" {
			t.Fatalf("advance: %+v, %v", advanced, err)
		}

		// Hold teardown after engine close so the expired session still occupies its slot.
		<-initialEngine.closed
		polled := make(chan error, 1)
		go func() {
			_, err := s.Poll(t.Context(), owner, initial.ID, nil)
			polled <- err
		}()
		synctest.Wait()
		select {
		case err := <-polled:
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("poll expired session during cleanup: %v", err)
			}
		default:
			t.Error("poll expired session waited for cleanup")
		}
		if _, err := s.Title(owner, initial.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("title of expired session during cleanup: %v", err)
		}

		close(releaseBinding)
		<-ss.done
		if _, err := s.Poll(t.Context(), owner, initial.ID, nil); !errors.Is(err, ErrNotFound) {
			t.Fatalf("poll expired session after cleanup: %v", err)
		}
	})
}

func TestDiscPollTimeoutDuringEngineInput(t *testing.T) {
	e := &sessionTestEngine{
		started: make(chan Disc, 1), closed: make(chan struct{}),
		inputStarted: make(chan struct{}), inputRelease: make(chan struct{}),
	}
	s := NewService(t.Context(), ServiceOptions{Poll: 20 * time.Millisecond, Factories: map[DiscFormat]Factory{DVD: func() Engine { return e }}})
	t.Cleanup(s.Close)
	defer close(e.inputRelease)
	owner := Owner{Viewer: 1, Grant: "grant"}
	first, err := s.Create(t.Context(), owner, DiscSessionRequest{TitleID: "dvd", Start: "topMenu", Viewport: Viewport{Width: 720, Height: 480}}, func(context.Context, context.Context) (Binding, error) {
		return Binding{Format: DVD}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ready, err := s.Poll(t.Context(), owner, first.ID, &first.Revision)
	if err != nil || ready.Revision != 2 {
		t.Fatalf("ready: %+v, %v", ready, err)
	}
	go func() {
		_, _ = s.Input(t.Context(), owner, first.ID, DiscInput{Revision: ready.Revision, Action: "key", Key: "ok"})
	}()
	select {
	case <-e.inputStarted:
	case <-time.After(time.Second):
		t.Fatal("engine input did not start")
	}
	polled := make(chan DiscSession, 1)
	go func() { got, _ := s.Poll(t.Context(), owner, first.ID, &ready.Revision); polled <- got }()
	select {
	case got := <-polled:
		if got.Revision != ready.Revision {
			t.Fatalf("poll returned revision %d", got.Revision)
		}
	case <-time.After(time.Second):
		t.Fatal("poll was blocked by engine input")
	}
}

func TestDiscCreateReturnsPreparingWhileSlowSourceOpens(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	e := &sessionTestEngine{started: make(chan Disc, 1), closed: make(chan struct{})}
	s := NewService(t.Context(), ServiceOptions{Factories: map[DiscFormat]Factory{DVD: func() Engine { return e }}})
	t.Cleanup(s.Close)
	owner := Owner{Viewer: 1}
	req := DiscSessionRequest{TitleID: "slow-dvd", Start: "topMenu", Viewport: Viewport{Width: 1280, Height: 720}}
	begin := time.Now()
	initial, err := s.Create(t.Context(), owner, req, func(ctx, _ context.Context) (Binding, error) {
		ReportPreparation(ctx, "indexing_disc", 0.25)
		close(started)
		select {
		case <-release:
			return Binding{Format: DVD}, nil
		case <-ctx.Done():
			return Binding{}, ctx.Err()
		}
	})
	if err != nil || time.Since(begin) > 500*time.Millisecond {
		t.Fatalf("fast create took %s: %v", time.Since(begin), err)
	}
	if initial.Revision != 1 || !initial.State.Preparing || initial.State.ProgressHint != "opening_disc" || initial.State.Mode != Scene || initial.State.Scene == nil || initial.State.Scene.Background == nil || initial.State.Scene.Background.Kind != "still" {
		t.Fatalf("preparing state = %+v", initial)
	}
	<-started
	indexing, err := s.Poll(t.Context(), owner, initial.ID, &initial.Revision)
	if err != nil || indexing.Revision != 2 || !indexing.State.Preparing || indexing.State.ProgressHint != "indexing_disc" || indexing.State.Progress == nil || *indexing.State.Progress != 0.25 {
		t.Fatalf("indexing state = %+v, %v", indexing, err)
	}
	close(release)
	ready, err := s.Poll(t.Context(), owner, initial.ID, &indexing.Revision)
	if err != nil || ready.Revision != 3 || ready.State.Preparing || ready.State.Scene == nil || ready.State.Scene.ID != "initial" {
		t.Fatalf("ready state = %+v, %v", ready, err)
	}
}

func TestDiscPreparationFailureIsTerminalAndReleasesCapacity(t *testing.T) {
	want := errors.New("candidate source_changed")
	closed := make(chan struct{})
	s := NewService(t.Context(), ServiceOptions{MaxPerViewer: 1, Factories: map[DiscFormat]Factory{DVD: func() Engine {
		return &sessionTestEngine{started: make(chan Disc, 1), closed: make(chan struct{})}
	}}})
	t.Cleanup(s.Close)
	owner := Owner{Viewer: 1}
	req := DiscSessionRequest{TitleID: "dvd", Start: "topMenu", Viewport: Viewport{Width: 720, Height: 480}}
	initial, err := s.Create(t.Context(), owner, req, func(context.Context, context.Context) (Binding, error) {
		return Binding{Close: func() { close(closed) }}, want
	})
	if err != nil {
		t.Fatal(err)
	}
	failed, err := s.Poll(t.Context(), owner, initial.ID, &initial.Revision)
	if err != nil || failed.Revision != 2 || failed.State.Mode != Ended || failed.State.Reason != "error" || !errors.Is(failed.State.PreparationError, want) {
		t.Fatalf("terminal state = %+v, %v", failed, err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("failed binding was not closed")
	}
	if _, err := s.Create(t.Context(), owner, req, func(context.Context, context.Context) (Binding, error) {
		return Binding{Format: DVD}, nil
	}); err != nil {
		t.Fatalf("failure retained capacity: %v", err)
	}
}

func TestDiscDeleteDuringPreparationCancelsAndReleasesEverything(t *testing.T) {
	started := make(chan struct{})
	closed := make(chan struct{})
	s := NewService(t.Context(), ServiceOptions{MaxPerViewer: 1, Factories: map[DiscFormat]Factory{DVD: func() Engine {
		return &sessionTestEngine{started: make(chan Disc, 1), closed: make(chan struct{})}
	}}})
	t.Cleanup(s.Close)
	owner := Owner{Viewer: 1}
	req := DiscSessionRequest{TitleID: "dvd", Start: "topMenu", Viewport: Viewport{Width: 720, Height: 480}}
	initial, err := s.Create(t.Context(), owner, req, func(ctx, _ context.Context) (Binding, error) {
		close(started)
		<-ctx.Done()
		return Binding{Close: func() { close(closed) }}, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	s.Delete(t.Context(), owner, initial.ID)
	select {
	case <-closed:
	default:
		t.Fatal("Delete returned before preparation cleanup")
	}
	if _, err := s.Poll(t.Context(), owner, initial.ID, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted preparation remains visible: %v", err)
	}
	if _, err := s.Create(t.Context(), owner, req, func(context.Context, context.Context) (Binding, error) {
		return Binding{Format: DVD}, nil
	}); err != nil {
		t.Fatalf("Delete retained capacity: %v", err)
	}
}

func TestDisablingDiscMenusCancelsInFlightPreparation(t *testing.T) {
	var enabledMu sync.Mutex
	enabled := true
	isEnabled := func() bool {
		enabledMu.Lock()
		defer enabledMu.Unlock()
		return enabled
	}
	started := make(chan struct{})
	canceled := make(chan struct{})
	s := NewService(t.Context(), ServiceOptions{Enabled: isEnabled, Factories: map[DiscFormat]Factory{DVD: func() Engine {
		return &sessionTestEngine{started: make(chan Disc, 1), closed: make(chan struct{})}
	}}})
	t.Cleanup(s.Close)
	owner := Owner{Viewer: 1}
	req := DiscSessionRequest{TitleID: "dvd", Start: "topMenu", Viewport: Viewport{Width: 720, Height: 480}}
	initial, err := s.Create(t.Context(), owner, req, func(ctx, _ context.Context) (Binding, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return Binding{}, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	enabledMu.Lock()
	enabled = false
	enabledMu.Unlock()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("turning off disc menus did not cancel preparation")
	}
	deadline := time.Now().Add(time.Second)
	for {
		if _, err := s.Poll(t.Context(), owner, initial.ID, nil); errors.Is(err, ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("disabled preparation remained registered")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDiscCreateFromSameDeviceSupersedesItsEarlierSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engines := make(chan *sessionTestEngine, 4)
		s := NewService(t.Context(), ServiceOptions{MaxPerViewer: 2, Factories: map[DiscFormat]Factory{DVD: func() Engine {
			e := &sessionTestEngine{started: make(chan Disc, 1), closed: make(chan struct{})}
			engines <- e
			return e
		}}})
		t.Cleanup(s.Close)
		owner := Owner{Viewer: 1, Grant: "tv"}
		req := DiscSessionRequest{IdempotencyKey: "first", TitleID: "dvd", Start: "topMenu", Viewport: Viewport{Width: 720, Height: 480}}
		bindingClosed := make(chan struct{})
		first, err := s.Create(t.Context(), owner, req, func(context.Context, context.Context) (Binding, error) {
			return Binding{Format: DVD, Close: func() { close(bindingClosed) }}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		ready, err := s.Poll(t.Context(), owner, first.ID, &first.Revision)
		if err != nil || ready.State.Mode != Scene {
			t.Fatalf("first ready = %+v, %v", ready, err)
		}
		firstEngine := <-engines
		waiting := make(chan DiscSession, 1)
		go func() {
			got, _ := s.Poll(t.Context(), owner, first.ID, &ready.Revision)
			waiting <- got
		}()
		synctest.Wait()

		retry, err := s.Create(t.Context(), owner, req, func(context.Context, context.Context) (Binding, error) {
			t.Error("idempotent retry bound a new session")
			return Binding{}, ErrInvalid
		})
		if err != nil || retry.ID != first.ID {
			t.Fatalf("idempotent retry = %+v, %v; want session %s", retry, err, first.ID)
		}

		req.IdempotencyKey = "second"
		second, err := s.Create(t.Context(), owner, req, func(context.Context, context.Context) (Binding, error) {
			return Binding{Format: DVD}, nil
		})
		if err != nil || second.ID == first.ID {
			t.Fatalf("second create = %+v, %v", second, err)
		}
		select {
		case <-firstEngine.closed:
		default:
			t.Fatal("superseded engine was not closed before the replacement was admitted")
		}
		select {
		case <-bindingClosed:
		default:
			t.Fatal("superseded binding was not closed before the replacement was admitted")
		}
		select {
		case got := <-waiting:
			if got.State.Mode != Ended || got.State.Reason != "superseded" {
				t.Fatalf("subscriber saw %+v, want ended/superseded", got.State)
			}
		case <-time.After(time.Second):
			t.Fatal("subscriber was not told the superseded session ended")
		}
		if _, err := s.Poll(t.Context(), owner, first.ID, nil); !errors.Is(err, ErrNotFound) {
			t.Fatalf("superseded session still visible: %v", err)
		}
		s.mu.Lock()
		live := len(s.sessions)
		s.mu.Unlock()
		if live != 1 {
			t.Fatalf("live sessions = %d, want 1", live)
		}
	})
}

func TestDiscCreateFromOtherDevicesKeepsViewerCap(t *testing.T) {
	s := NewService(t.Context(), ServiceOptions{MaxPerViewer: 2, Factories: map[DiscFormat]Factory{DVD: func() Engine {
		return &sessionTestEngine{started: make(chan Disc, 1), closed: make(chan struct{})}
	}}})
	t.Cleanup(s.Close)
	req := DiscSessionRequest{TitleID: "dvd", Start: "topMenu", Viewport: Viewport{Width: 720, Height: 480}}
	bind := func(context.Context, context.Context) (Binding, error) { return Binding{Format: DVD}, nil }
	tv, err := s.Create(t.Context(), Owner{Viewer: 1, Grant: "tv"}, req, bind)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(t.Context(), Owner{Viewer: 1, Grant: "phone"}, req, bind); err != nil {
		t.Fatalf("second device: %v", err)
	}
	if _, err := s.Create(t.Context(), Owner{Viewer: 1, Grant: "tablet"}, req, bind); !errors.Is(err, ErrCapacity) {
		t.Fatalf("third device: got %v, want ErrCapacity", err)
	}
	if _, err := s.Poll(t.Context(), Owner{Viewer: 1, Grant: "tv"}, tv.ID, nil); err != nil {
		t.Fatalf("another device's create closed the TV session: %v", err)
	}
}

func TestDiscShutdownPublishesTerminalReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(t.Context())
		s := NewService(parent, ServiceOptions{Factories: map[DiscFormat]Factory{
			DVD: func() Engine { return &featureTestEngine{available: true} },
		}})
		t.Cleanup(s.Close)
		owner := Owner{Viewer: 1, Grant: "test"}
		req := DiscSessionRequest{TitleID: "dvd", Start: "topMenu", Viewport: Viewport{Width: 720, Height: 480}}
		created, err := s.Create(t.Context(), owner, req, func(context.Context, context.Context) (Binding, error) {
			return Binding{Format: DVD}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		ready, err := s.Poll(t.Context(), owner, created.ID, &created.Revision)
		if err != nil {
			t.Fatal(err)
		}
		waiting := make(chan DiscSession, 1)
		go func() {
			state, _ := s.Poll(t.Context(), owner, created.ID, &ready.Revision)
			waiting <- state
		}()
		synctest.Wait()
		cancel()
		got := <-waiting
		if got.State.Mode != Ended || got.State.Reason != "server_shutdown" || got.State.Message == "" {
			t.Fatalf("shutdown subscriber received %+v", got.State)
		}
	})
}
