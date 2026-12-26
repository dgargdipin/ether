package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/service"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestShutdownWatchdogTermination(t *testing.T) {
	for _, tc := range []struct {
		name       string
		restart    bool
		supervised bool
		stepStuck  bool
		execErr    error
		wantExec   bool
		wantCode   int
	}{
		{name: "console restart", restart: true, wantExec: true},
		{name: "console restart failed", restart: true, wantExec: true, execErr: errors.New("exec failed"), wantCode: service.ExitCodeRestart},
		{name: "SCM restart", restart: true, supervised: true, wantCode: service.ExitCodeRestart},
		{name: "plain stop"},
		{name: "cleanup step stuck during a backup", stepStuck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			var codes []int
			var backupDone chan struct{}
			if tc.stepStuck {
				backupDone = make(chan struct{})
				defer close(backupDone)
			}
			s := &shutdownProgress{
				log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
				tracker:          startup.NewTracker("test", time.Now),
				startBackupDrain: func() <-chan struct{} { return backupDone },
				restarting:       func() bool { return tc.restart },
				terminate: func(restart bool) {
					terminateShutdown(restart, tc.supervised, func() error {
						calls = append(calls, "restart")
						return tc.execErr
					}, func() bool { return false }, func(code int) {
						calls = append(calls, "exit")
						codes = append(codes, code)
					})
				},
			}
			s.mu.Lock()
			s.beginLocked()
			var step *shutdownStep
			if tc.stepStuck {
				step = &shutdownStep{name: "blocked cleanup"}
				s.steps = append(s.steps, step)
			} else {
				s.deadline.Stop()
			}
			s.mu.Unlock()
			s.expire(step)

			wantCalls := []string{"exit"}
			if tc.wantExec {
				wantCalls = []string{"restart", "exit"}
			}
			if !reflect.DeepEqual(calls, wantCalls) || !reflect.DeepEqual(codes, []int{tc.wantCode}) {
				t.Fatalf("termination calls = %v and exit codes = %v, want %v and [%d]", calls, codes, wantCalls, tc.wantCode)
			}
		})
	}
}

type blockedRestartLog struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (w *blockedRestartLog) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.started)
		<-w.release
	})
	return len(p), nil
}

func TestShutdownWatchdogExitsWhileRestartLoggingHoldsMutex(t *testing.T) {
	output := &blockedRestartLog{started: make(chan struct{}), release: make(chan struct{})}
	a := &App{log: slog.New(slog.NewTextHandler(output, nil))}
	ctx, cancel := context.WithCancel(t.Context())
	a.bindRestart(ctx, cancel)
	a.restart.active = func() int { return 1 }

	scheduled := make(chan error, 1)
	go func() { scheduled <- a.scheduleRestart("owner requested restart", true) }()
	defer func() {
		cancel()
		close(output.release)
		if err := <-scheduled; err != nil {
			t.Errorf("schedule restart: %v", err)
		}
	}()
	select {
	case <-output.started:
	case <-time.After(2 * time.Second):
		t.Fatal("restart request did not reach its blocked log write")
	}

	exited := make(chan int, 1)
	progress := &shutdownProgress{
		log:              a.log,
		tracker:          startup.NewTracker("test", time.Now),
		startBackupDrain: func() <-chan struct{} { return nil },
		restarting:       a.restartRequested,
		terminate: func(restart bool) {
			terminateShutdown(restart, true, nil, func() bool { return false }, func(code int) { exited <- code })
		},
	}
	progress.limitServiceStop(time.Now().Add(-serviceStopLimit))
	select {
	case code := <-exited:
		if code != 0 {
			t.Fatalf("exit code = %d, want normal stop while restart is waiting for viewers", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watchdog waited for the restart mutex held by the blocked logger")
	}
}

func TestShutdownDrainsWatchWritesWhileUpgradeIsPending(t *testing.T) {
	ctx := t.Context()
	seedDir := t.TempDir()
	opts := serverStoreOptions(false)
	opts.DataDir, opts.Logger = seedDir, quietLog()
	old := store.WithMigrationCeiling(ctx, map[string]int{"availability_console_reads": 0, "availability_title_checks_retired": 0})
	db, _, err := store.OpenWith(old, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(username,title,is_owner,active,origin,created_at,updated_at)
		VALUES('fixture-owner','Fixture Owner',1,1,'local',1,1)`); err != nil {
		t.Fatal(err)
	}
	viewers, err := perfharness.MintCredentials(ctx, db, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CheckpointFull(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	withoutInternet(t)
	for _, tc := range []struct {
		name   string
		direct bool
		empty  bool
	}{
		{name: "Run"},
		{name: "concurrent Close", direct: true},
		{name: "empty at stop", empty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := copyFile(filepath.Join(seedDir, "ether.db"), filepath.Join(dir, "ether.db")); err != nil {
				t.Fatal(err)
			}
			configurePerfScale(t, dir, true, nil)
			checkShutdownWatchDrain(t, dir, viewers[0], tc.direct, tc.empty)
		})
	}
}

func checkShutdownWatchDrain(t *testing.T, dir string, viewer perfharness.Viewer, direct, empty bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		held, canceled, releaseIndex := make(chan string, 1), make(chan struct{}), make(chan struct{})
		var holdFirst sync.Once
		restore := store.HoldIndexBuilds(func(ctx context.Context, index string) {
			holdFirst.Do(func() {
				held <- index
				select {
				case <-ctx.Done():
					close(canceled)
				case <-releaseIndex:
				}
			})
		})
		t.Cleanup(restore)
		s := startIdleServer(t, dir, viewer)
		stopped := make(chan error, 1)
		directStop := make(chan struct{})
		stopDirect := sync.OnceFunc(func() { close(directStop) })
		go func() {
			if direct {
				<-directStop
				s.a.Close()
			}
			err := <-s.done
			if !direct {
				s.a.Close()
			}
			s.front.close()
			stopped <- err
		}()
		var stoppedOK bool
		defer func() {
			close(releaseIndex)
			stopDirect()
			s.cancel()
			if !stoppedOK {
				<-stopped
			}
		}()
		select {
		case index := <-held:
			if index != "availability_releases_state" || !store.OnlineUpgrade(ctx, s.a.db).Pending() {
				t.Fatalf("expected the deferred availability index, got %s", index)
			}
		case <-time.After(time.Minute):
			t.Fatalf("no upgrade writer reached its turn: %s", s.log.String())
		}
		_, finishCleanup, ok := s.a.workers.Enter(s.ctx)
		if !ok {
			t.Fatal("could not hold the app worker join")
		}
		releaseCleanup := sync.OnceFunc(finishCleanup)
		defer releaseCleanup()

		uid := viewer.ID
		mark, resume, late := core.MovieKey(1), core.MovieKey(2), core.EpisodeKey(1, 1, 1)
		if !empty {
			if err := s.a.state.Scrobble(ctx, uid, mark); err != nil {
				t.Fatal(err)
			}
			if err := s.a.state.Progress(ctx, uid, resume, 10*time.Minute, time.Hour, "paused"); err != nil {
				t.Fatal(err)
			}
			if pending := s.a.state.PendingWatchWrites(); pending != 2 {
				t.Fatalf("upgrade writer did not hold both writes: %d pending", pending)
			}
		}
		drained := s.a.state.WatchWritesIdle()

		// Let one HTTP request enter before shutdown, but delay the watch
		// report it carries until after the old eight-second deadline.
		inRequest := make(chan struct{})
		report := make(chan struct{})
		finishRequest := make(chan struct{})
		sendReport := sync.OnceFunc(func() { close(report) })
		endRequest := sync.OnceFunc(func() { close(finishRequest) })
		defer sendReport()
		defer endRequest()
		accepted := make(chan error, 1)
		response := make(chan int, 1)
		s.front.gate.Open(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(inRequest)
			<-report
			err := s.a.state.Scrobble(r.Context(), uid, late)
			accepted <- err
			<-finishRequest
			if err == nil {
				w.WriteHeader(http.StatusNoContent)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}))
		go func() {
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/late-watch-report", nil)
			res := httptest.NewRecorder()
			s.front.gate.ServeHTTP(res, req)
			response <- res.Code
		}()
		<-inRequest

		started := time.Now()
		if direct {
			stopDirect()
		} else {
			// A front door stop leaves Run's parent context active.
			s.front.errc <- http.ErrServerClosed
		}
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("shutdown did not cancel the serving upgrade writer")
		}
		if drained != nil {
			select {
			case <-drained:
			case <-time.After(2 * time.Second):
				t.Fatalf("early watch drain still has %d writes while the app worker join is held", s.a.state.PendingWatchWrites())
			}
		}

		writer, err := s.a.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback()
		time.Sleep(time.Until(started.Add(8100 * time.Millisecond)))
		sendReport()
		if err := <-accepted; err != nil {
			t.Fatalf("late HTTP report was rejected at %s: %v", time.Since(started), err)
		}
		if pending := s.a.state.PendingWatchWrites(); pending != 1 {
			t.Fatalf("late report should be queued behind the writer: got %d", pending)
		}
		lateIdle := s.a.state.WatchWritesIdle()

		// Hold both the HTTP response and final work joins across the cutoff.
		// Sealing must start on its own and still give the accepted report
		// a writer turn once the held transaction releases.
		time.Sleep(time.Until(started.Add(8650 * time.Millisecond)))
		if err := s.a.state.Scrobble(ctx, uid, core.MovieKey(3)); err == nil {
			t.Fatal("watch admission stayed open past the service cutoff")
		}
		if err := writer.Rollback(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-lateIdle:
		case <-time.After(time.Until(started.Add(watchFlushLimit))):
			t.Fatal("late HTTP report did not commit ahead of cleanup")
		}
		endRequest()
		if code := <-response; code != http.StatusNoContent {
			t.Fatalf("late request response = %d", code)
		}
		releaseCleanup()

		const totalStopBudget = 10 * time.Second
		select {
		case err := <-stopped:
			stoppedOK = true
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(totalStopBudget - time.Since(started)):
			t.Fatalf("stop exceeded %s: %s", totalStopBudget, s.log.String())
		}
		t.Logf("HTTP report accepted at 8.1s, total stop %s", time.Since(started))

		opts := serverStoreOptions(true)
		opts.DataDir, opts.Logger = dir, quietLog()
		reopened, _, err := store.OpenWith(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		if !store.OnlineUpgrade(ctx, reopened).Pending() {
			t.Fatal("upgrade no longer pending on restart")
		}
		if err := store.FinishUpgradeSnapshot(ctx, reopened); err != nil {
			t.Fatal(err)
		}
		keys := []core.RatingKey{late}
		if !empty {
			keys = append(keys, mark, resume)
		}
		for _, key := range keys {
			var count, offset, completions int64
			if err := reopened.QueryRowContext(ctx, `SELECT view_count,view_offset_ns FROM state_watch WHERE user_id=? AND rating_key=?`, uid, key).Scan(&count, &offset); err != nil {
				t.Fatalf("read persisted watch state for %s: %v", key, err)
			}
			if err := reopened.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_history WHERE user_id=? AND rating_key=? AND completed=1`, uid, key).Scan(&completions); err != nil {
				t.Fatal(err)
			}
			wantCount, wantOffset := int64(1), int64(0)
			if key == resume {
				wantCount, wantOffset = 0, int64(10*time.Minute)
			}
			if count != wantCount || offset != wantOffset || completions != wantCount {
				t.Errorf("%s persisted count=%d offset=%s completed history=%d; want %d, %s, %d",
					key, count, time.Duration(offset), completions, wantCount, time.Duration(wantOffset), wantCount)
			}
		}
	})
}

func TestSQLiteStopWatchdogSharesRequestJoinAndCleanupBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		terminated := make(chan time.Duration, 1)
		progress := &shutdownProgress{
			log:              quietLog(),
			tracker:          startup.NewTracker("test", time.Now),
			startBackupDrain: func() <-chan struct{} { return nil },
			restarting:       func() bool { return false },
			terminate:        func(bool) { terminated <- time.Since(started) },
		}
		if !progress.limitServiceStop(started) {
			t.Fatal("service stop timer was not armed")
		}
		a := &App{shutdown: progress}
		front := newFrontDoor(progress.tracker, progress.log)
		entered := make(chan struct{})
		releaseRequest := make(chan struct{})
		defer close(releaseRequest)
		front.gate.Open(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			close(entered)
			<-releaseRequest
		}))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		go front.gate.ServeHTTP(httptest.NewRecorder(), req)
		<-entered
		a.watchStop.admission = started.Add(watchAdmissionLimit)
		a.drainHTTP(front, 10*time.Second)
		if elapsed := time.Since(started); elapsed != watchAdmissionLimit {
			t.Fatalf("HTTP drain consumed %s of the shared budget", elapsed)
		}
		a.stopStep("test worker joins", startup.StopWork{Kind: "jobs"}, func() {
			time.Sleep(500 * time.Millisecond)
		})
		a.stopStep("test stuck cleanup", startup.StopWork{Kind: "services"}, func() {
			select {
			case elapsed := <-terminated:
				if elapsed < serviceStopLimit || elapsed >= 10*time.Second {
					t.Fatalf("service terminated after %s", elapsed)
				}
			case <-time.After(time.Until(started.Add(10 * time.Second))):
				t.Fatal("watchdog missed the total service stop window")
			}
		})
	})
}

func TestShutdownWaitsForRequestedBackup(t *testing.T) {
	backupDone := make(chan struct{})
	tracker := startup.NewTracker("test", time.Now)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &shutdownProgress{
		log:              log,
		tracker:          tracker,
		startBackupDrain: func() <-chan struct{} { return backupDone },
		restarting:       func() bool { return false },
		terminate:        func(bool) { t.Error("watchdog expired during a requested backup") },
	}
	s.mu.Lock()
	s.beginLocked()
	timer := s.deadline
	s.mu.Unlock()
	if timer != nil {
		t.Error("overall deadline armed during a requested backup")
	}
	if work := tracker.Snapshot().StopWork; work == nil || work.Kind != "backup" {
		t.Errorf("shutdown work = %+v, want backup", work)
	}
	if s.limitServiceStop(time.Now()) {
		t.Fatal("short service stop budget replaced an admitted backup")
	}
	s.expire(nil)
	s.mu.Lock()
	expired := s.expired
	s.mu.Unlock()
	if expired {
		t.Fatal("overall deadline expired while the backup was active")
	}

	a := &App{shutdown: s}
	front := newFrontDoor(tracker, log)
	drained := make(chan struct{})
	go func() {
		a.drainHTTP(front, time.Second)
		close(drained)
	}()
	select {
	case <-drained:
		t.Error("HTTP finished draining before the backup")
	default:
	}
	close(backupDone)
	select {
	case <-drained:
		s.finish()
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP did not finish draining after the backup")
	}
}
