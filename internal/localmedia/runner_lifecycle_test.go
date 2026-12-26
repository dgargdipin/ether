package localmedia

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRunnerKickAfterClose(t *testing.T) {
	svc, err := New(store.OpenTest(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	runner := NewRunner(svc, RunnerOptions{})
	runner.Close()
	runner.Kick("1")
	runner.KickScan("1")
	runner.KickDir("1", "movies")
	runner.Close() // Drain any work a regression allowed through.

	runner.mu.Lock()
	defer runner.mu.Unlock()
	if len(runner.roots) != 0 {
		t.Fatal("a kick registered a root after Close")
	}
}

func TestRunnerCloseDrainsQueuedKickWithoutStart(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	svc, err := New(store.OpenTest(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	finished := make(chan struct{})
	runner := NewRunner(svc, RunnerOptions{
		OnScanFinished: func(context.Context, Root) { close(finished) },
	})
	t.Cleanup(runner.Close)
	closed := make(chan struct{})
	func() {
		// Hold the lifecycle lock until Close has canceled the base
		// context so the accepted scan cannot start ahead of shutdown.
		life := runner.lifecycle(root.ID)
		life.mu.Lock()
		defer life.mu.Unlock()
		runner.KickScan(strconv.FormatInt(root.ID, 10))
		go func() {
			runner.Close()
			close(closed)
		}()
		select {
		case <-runner.baseCtx.Done():
		case <-ctx.Done():
			t.Fatal("Close did not cancel the base context")
		}
	}()

	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("Close did not drain the queued scan")
	}
	select {
	case <-finished:
	default:
		t.Fatal("Close returned before the queued scan finished")
	}
}

func TestRunnerCloseCancelsKickAfterStart(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	svc, err := New(store.OpenTest(t), Options{})
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	scanErr := make(chan error, 1)
	runner := NewRunner(svc, RunnerOptions{
		BeginIdentify: func(scanCtx context.Context) context.Context {
			close(entered)
			select {
			case <-scanCtx.Done():
				scanErr <- scanCtx.Err()
			case <-ctx.Done():
				scanErr <- ctx.Err()
			}
			return scanCtx
		},
	})
	t.Cleanup(runner.Close)
	if err := runner.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// Start with no roots so the only scan comes from the kick.
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner.KickScan(strconv.FormatInt(root.ID, 10))
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("kicked scan did not reach identification")
	}
	runner.Close()

	select {
	case err := <-scanErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("scan context error = %v, want context.Canceled", err)
		}
	default:
		t.Fatal("Close returned before the kicked scan left identification")
	}
}

// On a folder that the host shares into this system a file can arrive without
// an event. One check an hour finds it. A folder with events of its own is not
// checked, and neither is one that was scanned within the hour.
func TestRunnerChecksHostSharedFoldersHourly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		shared bool
		after  time.Duration
		found  bool
	}{
		{"shared, an hour later", true, time.Hour + time.Minute, true},
		{"shared, within the hour", true, 50 * time.Minute, false},
		{"local, an hour later", false, time.Hour + time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
			defer stop()
			db := store.OpenTest(t)
			svc, err := New(db, Options{})
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			root, err := svc.CreateRoot(ctx, 7, dir)
			if err != nil {
				t.Fatal(err)
			}
			scans := make(chan struct{}, 8)
			var later atomic.Int64
			runner := NewRunner(svc, RunnerOptions{
				PollInterval: 24 * time.Hour, SettleAge: time.Nanosecond,
				Clock:          func() time.Time { return time.Now().Add(time.Duration(later.Load())) },
				OnScanFinished: func(context.Context, Root) { scans <- struct{}{} },
			})
			runner.hostShared = func(string) (bool, error) { return tc.shared, nil }
			t.Cleanup(runner.Close)
			if err := runner.Start(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case <-scans:
			case <-ctx.Done():
				t.Fatal("the first scan did not finish")
			}
			// The folder stays watched, but nothing reports a change any more.
			id, life := strconv.FormatInt(root.ID, 10), runner.lifecycle(root.ID)
			life.mu.Lock()
			if life.observer == nil || !life.observer.Status(id).Watching {
				t.Fatal("the folder is not watched")
			}
			life.observer.Close()
			life.mu.Unlock()
			if err := os.WriteFile(filepath.Join(dir, "Film (2026).mkv"), make([]byte, 1<<20), 0o644); err != nil {
				t.Fatal(err)
			}
			later.Store(int64(tc.after))
			runner.pollOnceAll(ctx)
			var files int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM local_files`).Scan(&files); err != nil {
				t.Fatal(err)
			}
			if found := files == 1; found != tc.found {
				t.Errorf("found the new file: %v, want %v", found, tc.found)
			}
		})
	}
}

type playbackSwitch struct{ on atomic.Bool }

func (p *playbackSwitch) Busy(string) bool { return p.on.Load() }

// Somebody who opens a new file waits for that file alone: not for a scan that
// pauses while another film plays from the same drive, and not for an import
// that waits for the film to end.
func TestOpeningAFileWaitsForNoBackgroundWork(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	db := store.OpenTest(t)
	svc, err := New(db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, name := range []string{"First (2020).mkv", "Second (2021).mkv"} {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, 1<<20), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := svc.CreateRoot(ctx, 7, dir)
	if err != nil {
		t.Fatal(err)
	}
	var playback playbackSwitch
	var reads atomic.Int32
	entered, release := make(chan struct{}, 8), make(chan struct{})
	runner := NewRunner(svc, RunnerOptions{
		SettleAge: time.Nanosecond, Gate: &playback, ProbeLimit: func(Root) int { return 1 },
		ProbeFile: func(ctx context.Context, _ string) (Probe, error) {
			reads.Add(1)
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return Probe{}, ctx.Err()
			}
			return NewProbe(core.MediaInfo{Container: "matroska", Duration: time.Hour, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}}), nil
		},
	})
	t.Cleanup(runner.Close)
	id := strconv.FormatInt(root.ID, 10)
	background, endBackground := context.WithCancel(ctx)
	defer endBackground()
	scanned := make(chan struct{})
	go func() { // it lists both files, then reads the first
		_, _ = runner.PollOnce(background, id)
		close(scanned)
	}()
	<-entered
	if n := reads.Load(); n != 1 {
		t.Fatalf("the import reads %d files at once", n)
	}
	files := func() (ids []int64) {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT id FROM local_files ORDER BY relpath`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		return ids
	}()
	if len(files) != 2 {
		t.Fatalf("%d files", len(files))
	}

	// A scan of the folder holds it, as one that pauses for a film does.
	lock := svc.rootLock(root.ID)
	lock.Lock()
	defer lock.Unlock()
	playback.on.Store(true)
	opened := make(chan error, 2)
	for range 2 { // two people open the same film
		go func() { opened <- runner.ensureProbed(ctx, files[1], true) }()
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("the open waits for background work")
	}
	close(release)
	for range 2 {
		if err := <-opened; err != nil {
			t.Fatal(err)
		}
	}
	file, err := svc.GetFile(ctx, files[1])
	if err != nil {
		t.Fatal(err)
	}
	if probe, ok := ParseProbe(file.Probe); !ok || probe.Info.Video() == nil {
		t.Error("the facts read by the open were not kept")
	}
	if n := reads.Load(); n != 2 {
		t.Errorf("the files were read %d times, want once by the import and once for both people", n)
	}
	endBackground()
}

type gateFunc func() bool

func (f gateFunc) Busy(string) bool { return f() }

// An import that waits for playback to end holds no place for reading.
func TestImportWaitsForPlaybackEmptyHanded(t *testing.T) {
	svc, err := New(store.OpenTest(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	root := Root{ID: 1, Path: t.TempDir(), DeviceID: "drive"}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var runner *Runner
	asked, held := 0, 0
	runner = NewRunner(svc, RunnerOptions{
		ProbeFile: func(context.Context, string) (Probe, error) { return Probe{}, errors.New("unreadable") },
		Gate: gateFunc(func() bool {
			held = max(held, len(runner.deviceSemaphore(root, false)))
			if asked++; asked == 3 {
				stop()
			}
			return true
		}),
	})
	t.Cleanup(runner.Close)
	_, tried, err := runner.readProbe(ctx, root, File{Kind: KindVideo, RelPath: "a.mkv"}, func() scan.LinkResolver { return scan.LinkResolver{} }, nil, false)
	if tried || !errors.Is(err, context.Canceled) {
		t.Fatalf("read during playback: %v, %v", tried, err)
	}
	if held != 0 {
		t.Errorf("%d places are held during playback", held)
	}
}
