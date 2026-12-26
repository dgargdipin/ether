package app

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"runtime"
	"runtime/pprof"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/service"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	shutdownDeadline  = 60 * time.Second
	shutdownStepLimit = 30 * time.Second

	// From the first stop signal. Reserve time for accepted watch writes
	// after request admission ends, then for final resource cleanup.
	watchAdmissionLimit = 8500 * time.Millisecond
	watchFlushLimit     = 9250 * time.Millisecond
	serviceStopLimit    = 9500 * time.Millisecond
	serviceStopLogging  = 250 * time.Millisecond
)

type watchShutdown struct {
	mu          sync.Mutex
	stopUpgrade context.CancelFunc
	stopping    bool

	once      sync.Once
	admission time.Time
	deadline  time.Time
	flush     chan struct{}
	done      chan struct{}
	err       error
}

func (a *App) startWatchShutdown(fitServiceWindow bool) {
	s := &a.watchStop
	s.mu.Lock()
	s.stopping = true
	if s.stopUpgrade != nil {
		s.stopUpgrade()
	}
	s.mu.Unlock()

	s.once.Do(func() {
		if !fitServiceWindow || a.state == nil || a.db == nil || store.DialectOf(a.db) != store.SQLite {
			return
		}
		started := time.Now()
		// An already requested backup retains its existing drain window.
		if progress := a.shutdown; progress != nil {
			if !progress.limitServiceStop(started) {
				return
			}
		} else if a.backups.BeginShutdown() != nil {
			return
		}
		s.mu.Lock()
		s.admission = started.Add(watchAdmissionLimit)
		s.deadline = started.Add(watchFlushLimit)
		s.flush, s.done = make(chan struct{}), make(chan struct{})
		s.mu.Unlock()
		go a.drainStoppingWatchWrites(s)
	})
}

func (a *App) drainStoppingWatchWrites(s *watchShutdown) {
	defer close(s.done)
	admission, stopAdmission := context.WithDeadline(context.Background(), s.admission)
	defer stopAdmission()
	// Give the initial backlog the writer while it drains. Release the
	// hold once idle so request and component shutdown can keep making
	// progress. The final drain covers reports from still-open listeners.
	if idle := a.state.WatchWritesIdle(); idle != nil {
		release := store.HoldBackgroundWriters(admission, a.db)
		select {
		case <-idle:
		case <-s.flush:
		case <-admission.Done():
		}
		release()
	}
	select {
	case <-s.flush:
	case <-admission.Done():
	}
	ctx, cancel := context.WithDeadline(context.Background(), s.deadline)
	defer cancel()
	defer store.HoldBackgroundWriters(ctx, a.db)()
	s.err = a.state.ClosePendingWatchWrites(ctx)
	if s.err != nil {
		a.log.Warn("state: watch progress lost at shutdown", "err", s.err, "pending", a.state.PendingWatchWrites())
	}
}

func (a *App) closeWatchState() {
	a.startWatchShutdown(a.front.Load() != nil)
	s := &a.watchStop
	deadline := time.Now().Add(5 * time.Second)
	if s.done != nil {
		close(s.flush)
		<-s.done
		deadline = s.deadline
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if err := a.state.Close(ctx); err != nil && s.err == nil {
		a.log.Warn("state: watch progress lost at shutdown", "err", err, "pending", a.state.PendingWatchWrites())
	}
}

// shutdownProgress is owned by Serve. Cleanup stays sequential: if a join
// expires, the process must exit instead of closing resources still in use.
type shutdownProgress struct {
	mu               sync.Mutex
	log              *slog.Logger
	tracker          *startup.Tracker
	deadline         *time.Timer
	serviceDeadline  time.Time
	startBackupDrain func() <-chan struct{}
	reportProgress   func()
	backupDone       <-chan struct{}
	started          bool
	steps            []*shutdownStep
	restarting       func() bool
	terminate        func(bool)
	finished         bool
	expired          bool
}

type shutdownStep struct {
	name string
	work startup.StopWork
}

// beginLocked also covers the interval from cancellation until Run reaches
// its shutdown path, for example if a ready server is still publishing itself.
func (s *shutdownProgress) beginLocked() {
	if s.finished || s.started {
		return
	}
	s.started = true
	s.backupDone = s.startBackupDrain()
	s.tracker.Set(startup.PhaseStopping)
	if s.backupDone == nil {
		s.tracker.SetStopWork(startup.StopWork{Kind: "services"})
		s.armDeadlineLocked()
		return
	}
	s.tracker.SetStopWork(startup.StopWork{Kind: "backup"})
	go func(done <-chan struct{}) {
		<-done
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.finished && !s.expired {
			s.armDeadlineLocked()
		}
	}(s.backupDone)
}

func (s *shutdownProgress) limitServiceStop(started time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beginLocked()
	if s.backupDone != nil {
		return false
	}
	s.serviceDeadline = started.Add(serviceStopLimit)
	if s.deadline != nil {
		s.deadline.Stop()
	}
	s.armDeadlineLocked()
	return true
}

func (s *shutdownProgress) armDeadlineLocked() {
	wait := shutdownDeadline
	if !s.serviceDeadline.IsZero() {
		wait = time.Until(s.serviceDeadline)
	}
	s.deadline = time.AfterFunc(wait, func() { s.expire(nil) })
}

func (s *shutdownProgress) finish() {
	s.mu.Lock()
	if s.expired {
		s.mu.Unlock()
		// The watchdog owns process termination once it commits to expiry.
		select {}
	}
	defer s.mu.Unlock()
	s.finished = true
	if s.deadline != nil {
		s.deadline.Stop()
	}
}

func (s *shutdownProgress) expire(step *shutdownStep) {
	s.mu.Lock()
	if s.finished || s.expired || (step == nil && s.deadline == nil) {
		s.mu.Unlock()
		return
	}
	var blocked []string
	active := step == nil
	for _, pending := range s.steps {
		active = active || pending == step
		blocked = append(blocked, pending.name)
	}
	if !active {
		s.mu.Unlock()
		return
	}
	s.expired = true
	logging := 2 * time.Second
	if !s.serviceDeadline.IsZero() {
		logging = serviceStopLogging
	}
	if len(blocked) == 0 {
		blocked = append(blocked, "Run or shutdown finalization")
	}
	s.mu.Unlock()

	// Bound diagnostic output without skipping the selected restart path if
	// a logger or its destination stalls.
	restart := s.restarting()
	logged := make(chan struct{})
	go func() {
		defer close(logged)
		var summary bytes.Buffer
		_ = pprof.Lookup("goroutine").WriteTo(&summary, 1)
		s.log.Error("shutdown deadline exceeded", "restart", restart,
			"blocked_components", blocked, "goroutines", summary.String())
	}()
	timer := time.NewTimer(logging)
	defer timer.Stop()
	select {
	case <-logged:
	case <-timer.C:
	}
	s.terminate(restart)
}

func terminateShutdown(restart, supervisedRestart bool, restartProcess func() error, cleanServiceStop func() bool, exit func(int)) {
	if !restart {
		if !cleanServiceStop() {
			exit(0)
		}
		return
	}
	if !supervisedRestart && restartProcess() == nil {
		// Windows console restart spawned a replacement.
		exit(0)
		return
	}
	exit(service.ExitCodeRestart)
}

func (a *App) stopStep(name string, work startup.StopWork, fn func()) {
	s := a.shutdown
	if s == nil {
		fn()
		return
	}
	step := &shutdownStep{name: name, work: work}
	s.mu.Lock()
	s.beginLocked()
	s.steps = append(s.steps, step)
	s.tracker.SetStopWork(work)
	if s.reportProgress != nil {
		s.reportProgress()
	}
	s.mu.Unlock()

	started := time.Now()
	timer := time.AfterFunc(shutdownStepLimit, func() { s.expire(step) })
	defer func() {
		timer.Stop()
		if elapsed := time.Since(started); elapsed >= time.Second {
			s.log.Info("shutdown step finished", "step", name, "duration", elapsed)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, active := range s.steps {
			if active == step {
				s.steps = append(s.steps[:i], s.steps[i+1:]...)
				break
			}
		}
		if n := len(s.steps); n != 0 {
			s.tracker.SetStopWork(s.steps[n-1].work)
		}
	}()
	fn()
}

func (a *App) drainHTTP(front *frontDoor, timeout time.Duration) {
	var backupDone <-chan struct{}
	if s := a.shutdown; s != nil {
		s.mu.Lock()
		s.beginLocked()
		backupDone = s.backupDone
		s.mu.Unlock()
	} else {
		backupDone = a.backups.BeginShutdown()
	}
	var mainIdle, consoleIdle <-chan struct{}
	if backupDone != nil {
		a.stopStep("close HTTP admission", startup.StopWork{Kind: "backup"}, func() {
			mainIdle, consoleIdle = front.beginCloseGates()
		})
		<-backupDone
	}
	a.stopStep("HTTP request drain", startup.StopWork{Kind: "requests"}, func() {
		deadline := time.Now().Add(timeout)
		a.watchStop.mu.Lock()
		admission := a.watchStop.admission
		a.watchStop.mu.Unlock()
		if !admission.IsZero() && admission.Before(deadline) {
			deadline = admission
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		if backupDone == nil {
			front.closeGates(ctx)
			return
		}
		drainGates(ctx, mainIdle, consoleIdle)
	})
}

func (a *App) stopCloser(close func()) {
	fn := runtime.FuncForPC(reflect.ValueOf(close).Pointer())
	a.stopStep(fn.Name(), startup.StopWork{Kind: "services"}, close)
}

// shutdownCloser registers descriptive progress for a component without
// changing the caller's cleanup order or its synchronous join.
func (a *App) shutdownCloser(name, kind string, fn func()) func() {
	return func() { a.stopStep(name, startup.StopWork{Kind: kind}, fn) }
}

func (a *App) stopCluster() {
	a.stopStep("cluster leases and membership", startup.StopWork{Kind: "cluster"}, func() {
		_ = a.cluster.Close()
	})
}

func (a *App) closeDatabase() {
	if err := a.db.Close(); err != nil {
		a.log.Warn("database close failed", "err", err)
	}
}
