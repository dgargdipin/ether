package state

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPendingScrobbleRetriesExpiredTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s := New(store.OpenTest(t), Options{PendingSQLite: true})
	t.Cleanup(func() {
		if err := s.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	firstAttempt := true
	s.SetJournalGate(func(ctx context.Context, tx *sql.Tx, _ int64) (int64, bool, error) {
		if firstAttempt {
			firstAttempt = false
			<-ctx.Done()
			// Ensure the attempt reaches Commit after rollback has started.
			_ = tx.Rollback()
		}
		return 0, false, nil
	})
	key := core.EpisodeKey(77242, 1, 1)
	committed := make(chan Event, 1)
	defer s.Subscribe(func(ev Event) {
		if ev.Kind == EventScrobble {
			committed <- ev
		}
	})()
	if err := s.Scrobble(ctx, 1, key); err != nil {
		t.Fatal(err)
	}
	select {
	case <-committed:
	case <-ctx.Done():
		t.Fatalf("scrobble did not commit after the expired attempt: %v", ctx.Err())
	}
	ws, err := s.Get(ctx, 1, key)
	if err != nil || ws.ViewCount != 1 {
		t.Fatalf("watch state after retry: %+v, %v", ws, err)
	}
}

func TestPendingTimelinePreservesEarlyResume(t *testing.T) {
	const resumeAfter = 4 * time.Minute
	ws := core.WatchStatus{ViewOffset: 9 * time.Minute, Duration: time.Hour}
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		origin Origin
		disc   bool
		want   time.Duration
	}{
		{name: "standalone"},
		{name: "live", origin: Origin{Surface: "vela", SessionID: "restart"}, want: ws.ViewOffset},
		{name: "disc", disc: true, want: ws.ViewOffset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, offset := range []time.Duration{0, 3 * time.Minute} {
				write := pendingWrite{kind: watchProgress, progress: progressWrite{
					at: at, state: "stopped", offset: offset, origin: tc.origin, discAuthored: tc.disc,
				}}
				got := overlayPending(ws, write, false, time.Time{}, resumeAfter)
				if got.ViewOffset != tc.want {
					t.Errorf("at %s: resume = %s, want %s", offset, got.ViewOffset, tc.want)
				}
			}
		})
	}
}

func TestPendingStopSurvivesWriterAndCompletionIsNotDowngraded(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "watch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{PendingSQLite: true})
	defer s.Close(ctx)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(234)
	if err := s.Progress(ctx, 1, key, 50*time.Minute, 100*time.Minute, "stopped"); err != nil {
		t.Fatal(err)
	}
	ws, err := s.Get(ctx, 1, key)
	if err != nil || ws.ViewOffset != 50*time.Minute {
		t.Fatalf("pending stop: %+v, %v", ws, err)
	}
	items, err := s.InProgress(ctx, 1, 10)
	if err != nil || len(items) != 1 || items[0].ViewOffset != 50*time.Minute {
		t.Fatalf("pending continue watching: %+v, %v", items, err)
	}
	other := core.MovieKey(235)
	stopped := core.MovieKey(236)
	if err := s.Progress(ctx, 1, stopped, 35*time.Minute, 100*time.Minute, "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := s.Progress(ctx, 1, other, 40*time.Minute, 100*time.Minute, "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := s.Scrobble(ctx, 1, other); err != nil {
		t.Fatal(err)
	}
	if err := s.Progress(ctx, 1, other, 20*time.Minute, 100*time.Minute, "playing"); err != nil {
		t.Fatal(err)
	}
	marked, err := s.Get(ctx, 1, other)
	if err != nil || marked.ViewCount != 1 || marked.ViewOffset != 0 || marked.Duration != 100*time.Minute {
		t.Fatalf("pending scrobble: %+v, %v", marked, err)
	}
	if err := s.Progress(ctx, 1, key, 95*time.Minute, 100*time.Minute, "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := s.Progress(ctx, 1, key, 20*time.Minute, 100*time.Minute, "playing"); err != nil {
		t.Fatal(err)
	}
	ws, err = s.Get(ctx, 1, key)
	if err != nil || ws.ViewCount != 1 || ws.ViewOffset != 0 {
		t.Fatalf("pending completion: %+v, %v", ws, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.pending.mu.Lock()
		n := len(s.pending.entries)
		s.pending.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pending write not applied")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ws, err = s.Get(ctx, 1, key)
	if err != nil || ws.ViewCount != 1 || ws.ViewOffset != 0 {
		t.Fatalf("applied completion: %+v, %v", ws, err)
	}
	marked, err = s.Get(ctx, 1, other)
	if err != nil || marked.ViewCount != 1 || marked.Duration != 100*time.Minute {
		t.Fatalf("applied scrobble: %+v, %v", marked, err)
	}
	ws, err = s.Get(ctx, 1, stopped)
	if err != nil || ws.ViewOffset != 35*time.Minute {
		t.Fatalf("applied stop: %+v, %v", ws, err)
	}
}
