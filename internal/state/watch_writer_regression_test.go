package state

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/plextimeline"
)

const writerTestDuration = 1000 * time.Second

func requireWriterStatus(t *testing.T, s *State, key core.RatingKey, views int, offset time.Duration) {
	t.Helper()
	got, err := s.Get(t.Context(), 1, key)
	if err != nil || got.ViewCount != views || got.ViewOffset != offset {
		t.Fatalf("watch state = %+v, %v, want %d views and offset %v", got, err, views, offset)
	}
}

func requireWriterHistory(t *testing.T, s *State, views int) {
	t.Helper()
	var count int
	if err := s.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM state_history WHERE completed=1").Scan(&count); err != nil || count != views {
		t.Fatalf("completed history = %d, %v, want %d", count, err, views)
	}
}

func holdWriterQueue(t *testing.T, s *State) *pendingWrites {
	t.Helper()
	p := &pendingWrites{s: s, entries: map[progressKey]pendingWrite{}, wake: make(chan struct{}, 1)}
	s.pending = p
	t.Cleanup(func() { s.pending = nil })
	return p
}

func replayWriterQueue(t *testing.T, p *pendingWrites) {
	t.Helper()
	k, w, ok := p.next()
	if !ok {
		t.Fatal("missing pending action")
	}
	for range 2 {
		if err := p.apply(t.Context(), k, w); err != nil {
			t.Fatal(err)
		}
	}
	p.acknowledge(k, w)
}

func TestWatchWritersShareCompletionLatch(t *testing.T) {
	for _, plexFirst := range []bool{true, false} {
		name := "ordinary then Plex"
		if plexFirst {
			name = "Plex then ordinary"
		}
		t.Run(name, func(t *testing.T) {
			s, now := newTestState(t)
			key := core.MovieKey(33)
			writer := timeline.Writer{State: s, Store: &timeline.Store{}, Now: func() time.Time { return *now }}
			plex := func(offset time.Duration, session string) {
				t.Helper()
				*now = now.Add(time.Second)
				ctx := WithOrigin(t.Context(), Origin{Surface: "plex", ClientID: "tv", SessionID: session})
				if _, err := writer.StoreTimeline(ctx, 1, key, offset, writerTestDuration, "playing", "", nil); err != nil {
					t.Fatal(err)
				}
			}
			ordinary := func(offset time.Duration, status string) {
				t.Helper()
				*now = now.Add(time.Second)
				ctx := WithOrigin(t.Context(), Origin{Surface: "jellyfin", ClientID: "phone"})
				if err := s.Progress(ctx, 1, key, offset, writerTestDuration, status); err != nil {
					t.Fatal(err)
				}
			}

			plex(100*time.Second, "first")
			if plexFirst {
				plex(950*time.Second, "first")
				ordinary(950*time.Second, "stopped")
			} else {
				ordinary(950*time.Second, "stopped")
				plex(950*time.Second, "first")
			}
			requireWriterStatus(t, s, key, 1, 0)
			requireWriterHistory(t, s, 1)

			plex(120*time.Second, "rewatch")
			ordinary(950*time.Second, "stopped")
			ordinary(960*time.Second, "stopped")
			requireWriterStatus(t, s, key, 2, 0)
			requireWriterHistory(t, s, 2)

			*now = now.Add(time.Second)
			clear := 0
			if _, err := writer.StoreTimeline(t.Context(), 1, key, 0, writerTestDuration, "stopped", "", &clear); err != nil {
				t.Fatal(err)
			}
			requireWriterStatus(t, s, key, 0, 0)
			ordinary(950*time.Second, "stopped")
			requireWriterStatus(t, s, key, 1, 0)
			requireWriterHistory(t, s, 3)
		})
	}
}

func TestPendingRewatchKeepsActivationBeforeCompletion(t *testing.T) {
	s, now := newTestState(t)
	key := core.MovieKey(34)
	report := func(offset time.Duration, status string) {
		t.Helper()
		*now = now.Add(time.Second)
		if err := s.Progress(t.Context(), 1, key, offset, writerTestDuration, status); err != nil {
			t.Fatal(err)
		}
	}
	report(950*time.Second, "stopped")
	p := holdWriterQueue(t, s)
	report(120*time.Second, "playing")
	requireWriterStatus(t, s, key, 1, 120*time.Second)
	report(950*time.Second, "stopped")
	requireWriterStatus(t, s, key, 2, 0)
	replayWriterQueue(t, p)
	requireWriterStatus(t, s, key, 2, 0)
	requireWriterHistory(t, s, 2)
}

func TestPendingWatchTerminalAllowsNewSessionAndRejectsLateReports(t *testing.T) {
	for _, kind := range []watchActionKind{watchProgress, watchScrobble, watchUnscrobble} {
		t.Run(string(kind), func(t *testing.T) {
			s, now := newTestState(t)
			key := core.MovieKey(35)
			p := holdWriterQueue(t, s)
			writer := timeline.Writer{State: s, Store: &timeline.Store{}, Now: func() time.Time { return *now }}
			origin := Origin{Surface: "plex", ClientID: "tv", SessionID: "old"}
			old := WithOrigin(t.Context(), origin)
			origin.SessionID = "new"
			fresh := WithOrigin(t.Context(), origin)
			report := func(ctx context.Context, off time.Duration, changed bool, views int, saved time.Duration) {
				t.Helper()
				*now = now.Add(time.Second)
				got, err := writer.StoreTimeline(ctx, 1, key, off, writerTestDuration, "playing", "", nil)
				if err != nil || got.Changed != changed || got.ViewCount != views || got.ViewOffset != saved {
					t.Fatalf("timeline = %+v, %v, want changed=%t views=%d offset=%v", got, err, changed, views, saved)
				}
				requireWriterStatus(t, s, key, views, saved)
			}

			markOrigin := origin
			markOrigin.SessionID = ""
			if kind != watchProgress {
				*now = now.Add(time.Second)
				if err := s.Progress(old, 1, key, 150*time.Second, writerTestDuration, "playing"); err != nil {
					t.Fatal(err)
				}
			}
			*now = now.Add(time.Second)
			var err error
			views, saved := 0, time.Duration(0)
			switch kind {
			case watchProgress:
				saved = 200 * time.Second
				err = s.Progress(old, 1, key, saved, writerTestDuration, "stopped")
			case watchScrobble:
				views = 1
				err = s.Scrobble(WithOrigin(t.Context(), markOrigin), 1, key)
			case watchUnscrobble:
				err = s.Unscrobble(WithOrigin(t.Context(), markOrigin), 1, key)
			}
			if err != nil {
				t.Fatal(err)
			}
			report(old, 300*time.Second, false, views, saved)
			report(fresh, 400*time.Second, true, views, 400*time.Second)
			report(old, 500*time.Second, false, views, 400*time.Second)
			replayWriterQueue(t, p)
			requireWriterStatus(t, s, key, views, 400*time.Second)
			requireWriterHistory(t, s, views)
		})
	}
}
