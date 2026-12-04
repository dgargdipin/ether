package core

import (
	"context"
	"errors"
	"testing"
)

func TestSeasonLookupAnswerKeepsFailuresAndRetriesAbandonedFetches(t *testing.T) {
	l := SeasonLookupFrom(WithSeasonLookup(t.Context()))
	fetches := 0
	timedOut := func() (any, error) { fetches++; return nil, context.DeadlineExceeded }
	for range 2 {
		if _, err := l.Answer(t.Context(), "a", timedOut); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
	}
	if fetches != 1 {
		t.Fatalf("a timed-out fetch ran %d times, want once for everyone", fetches)
	}

	// The first caller left before its answer came: the next one asks again.
	gone, cancel := context.WithCancel(t.Context())
	fetches = 0
	if _, err := l.Answer(gone, "b", func() (any, error) { fetches++; cancel(); return nil, context.Canceled }); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	v, err := l.Answer(t.Context(), "b", func() (any, error) { fetches++; return "ok", nil })
	if err != nil || v != "ok" || fetches != 2 {
		t.Fatalf("after an abandoned fetch: %v %v, %d fetches", v, err, fetches)
	}
	if l.ID() == SeasonLookupFrom(WithSeasonLookup(t.Context())).ID() {
		t.Fatal("two season lookups share an id")
	}
}

func TestSeasonLookupTurnRunsOneRequestPerSource(t *testing.T) {
	l := SeasonLookupFrom(WithSeasonLookup(t.Context()))
	done, err := l.Turn(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if other, err := l.Turn(t.Context(), "b"); err != nil {
		t.Fatalf("another source waited: %v", err)
	} else {
		other()
	}
	waiting, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.Turn(waiting, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a second request of the source got a turn: %v", err)
	}
	done()
	if next, err := l.Turn(t.Context(), "a"); err != nil {
		t.Fatalf("after the first turn ended: %v", err)
	} else {
		next()
	}
}

func TestSeasonLookupTurnRefusesALeftCaller(t *testing.T) {
	l := SeasonLookupFrom(WithSeasonLookup(t.Context()))
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for range 100 {
		if done, err := l.Turn(gone, "a"); err == nil {
			done()
			t.Fatal("a caller that left got the free turn")
		}
	}
	done, err := l.Turn(t.Context(), "a")
	if err != nil {
		t.Fatalf("the turn was left taken: %v", err)
	}
	done()
}
