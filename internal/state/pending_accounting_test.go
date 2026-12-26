package state

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPendingProgressAccountingSurvivesCancellationAndRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "watch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{PendingSQLite: true})
	defer func() {
		if err := s.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()

	type requestValueKey struct{}
	request, cancelRequest := context.WithCancel(context.WithValue(ctx, requestValueKey{}, true))
	defer cancelRequest()
	origin := Origin{Surface: "emby", SessionID: "tv"}
	request = WithOrigin(perftrace.WithOrigin(request, "http emby"), origin)
	request, outer := store.WithQueryStats(request)
	request, stats := store.WithQueryStats(request)
	attempts := 0
	s.SetJournalGate(func(attempt context.Context, _ *sql.Tx, _ int64) (int64, bool, error) {
		attempts++
		if store.QueryStatsFrom(attempt) != stats || perftrace.Origin(attempt) != "http emby" || originFrom(attempt) != origin {
			t.Error("worker lost the request's SQL accounting or playback origin")
		}
		if attempt.Value(requestValueKey{}) != nil || attempt.Err() != nil {
			t.Error("worker inherited request values or cancellation")
		}
		if deadline, ok := attempt.Deadline(); !ok || time.Until(deadline) > 250*time.Millisecond {
			t.Error("worker lost its attempt deadline")
		} else if attempts == 1 {
			// The watch transaction already holds the store's writer gate.
			// A second writer with the same attempt context and accounting
			// queues behind it until the attempt expires.
			contender, err := db.BeginTx(attempt, nil)
			if err == nil {
				_ = contender.Rollback()
			}
			if !errors.Is(err, store.ErrWriteGateBusy) || !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("competing writer did not reach its deadline at the store gate: %v", err)
			}
			if stats.WaitTimes().WriterGate <= 0 {
				t.Error("competing writer did not wait in the store's writer queue")
			}
		}
		if attempts == 1 {
			select {
			case <-attempt.Done():
				return 0, false, attempt.Err()
			case <-ctx.Done():
				return 0, false, ctx.Err()
			}
		}
		return 0, false, nil
	})

	key := core.MovieKey(321)
	if err := s.lockWrites(ctx); err != nil {
		t.Fatal(err)
	}
	err = s.Progress(request, 1, key, 30*time.Minute, time.Hour, "stopped")
	cancelRequest()
	s.unlockWrites()
	if err != nil {
		t.Fatal(err)
	}
	if idle := s.WatchWritesIdle(); idle != nil {
		select {
		case <-idle:
		case <-ctx.Done():
			t.Fatal("pending progress did not drain after retry")
		}
	}
	if attempts < 2 {
		t.Fatalf("journal attempts = %d, want at least two", attempts)
	}
	var loads, saves int64
	for _, statement := range stats.Statements() {
		switch {
		case strings.Contains(statement.SQL, "FROM state_watch WHERE"):
			loads += statement.Count
		case strings.HasPrefix(statement.SQL, "INSERT INTO state_watch("):
			saves += statement.Count
		}
	}
	if loads < 2 || saves < 2 || stats.WriteTransactions() < 2 || stats.LockWait() <= 0 {
		t.Fatalf("retry accounting: loads=%d saves=%d transactions=%d wait=%s", loads, saves, stats.WriteTransactions(), stats.LockWait())
	}
	if stats.Queries() != outer.Queries() || stats.Reads() != outer.Reads() || stats.Writes() != outer.Writes() ||
		stats.Rows() != outer.Rows() || stats.WriteTransactions() != outer.WriteTransactions() || stats.LockWait() != outer.LockWait() {
		t.Fatal("worker did not preserve nested accounting")
	}
	requireWriterStatus(t, s, key, 0, 30*time.Minute)
}

func TestPendingProgressAccountingFollowsCoalescedChain(t *testing.T) {
	s, now := newTestState(t)
	p := holdWriterQueue(t, s)
	key := core.MovieKey(322)
	emby := Origin{Surface: "emby", SessionID: "tv"}
	jellyfin := Origin{Surface: "jellyfin", SessionID: "phone"}
	submit := func(user int64, origin Origin, sqlOrigin string, offset time.Duration) *store.QueryStats {
		t.Helper()
		*now = now.Add(time.Second)
		request := WithOrigin(perftrace.WithOrigin(t.Context(), sqlOrigin), origin)
		request, stats := store.WithQueryStats(request)
		if err := s.Progress(request, user, key, offset, time.Hour, "playing"); err != nil {
			t.Fatal(err)
		}
		return stats
	}

	discarded := submit(1, emby, "older emby request", 10*time.Minute)
	before := submit(1, emby, "http emby", 20*time.Minute)
	*now = now.Add(time.Second)
	if err := s.Scrobble(t.Context(), 1, key); err != nil {
		t.Fatal(err)
	}
	after := submit(1, jellyfin, "http jellyfin", 40*time.Minute)
	otherViewer := submit(2, emby, "other viewer", 15*time.Minute)

	type attribution struct {
		stats     *store.QueryStats
		sqlOrigin string
		origin    Origin
	}
	var applied []attribution
	s.SetJournalGate(func(ctx context.Context, _ *sql.Tx, _ int64) (int64, bool, error) {
		applied = append(applied, attribution{store.QueryStatsFrom(ctx), perftrace.Origin(ctx), originFrom(ctx)})
		return 0, false, nil
	})
	flushCtx, flusher := store.WithQueryStats(perftrace.WithOrigin(t.Context(), "flusher"))
	if err := s.lockWrites(flushCtx); err != nil {
		t.Fatal(err)
	}
	events, _, err := s.foldPendingWatchLocked(flushCtx, 1, []core.RatingKey{key})
	s.unlockWrites()
	if err != nil {
		t.Fatal(err)
	}
	want := []attribution{{before, "http emby", emby}, {}, {after, "http jellyfin", jellyfin}}
	if !slices.Equal(applied, want) {
		t.Fatalf("applied attribution = %+v, want %+v", applied, want)
	}
	if len(events) != 3 || events[0].Origin != emby || events[1].Kind != EventScrobble || events[2].Origin != jellyfin {
		t.Fatalf("replayed events = %+v", events)
	}
	for _, stats := range []*store.QueryStats{before, after} {
		if stats.Reads() == 0 || stats.Writes() == 0 || stats.WriteTransactions() != 1 {
			t.Fatalf("action accounting: reads=%d writes=%d transactions=%d", stats.Reads(), stats.Writes(), stats.WriteTransactions())
		}
	}
	if discarded.Queries() != 0 || flusher.Queries() != 0 || otherViewer.Queries() != 0 {
		t.Fatalf("SQL leaked across actions: discarded=%d flusher=%d other viewer=%d", discarded.Queries(), flusher.Queries(), otherViewer.Queries())
	}
	if len(p.snapshot(1, []core.RatingKey{key})) != 0 || len(p.snapshot(2, []core.RatingKey{key})) != 1 {
		t.Fatal("fold did not isolate the requested viewer")
	}
	requireWriterStatus(t, s, key, 1, 40*time.Minute)
}
