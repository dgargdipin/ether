package app

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestStartSettles(t *testing.T) {
	settled := func(t *testing.T, busy func(since time.Duration) bool, want time.Duration) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			if err := awaitSettled(t.Context(), func() bool { return busy(time.Since(start)) }); err != nil {
				t.Fatal(err)
			}
			if took := time.Since(start); took < want-200*time.Millisecond || took > want+200*time.Millisecond {
				t.Fatalf("settled after %v, want %v", took, want)
			}
		})
	}
	settled(t, func(time.Duration) bool { return false }, upgradeHeadStart)
	settled(t, func(since time.Duration) bool { return since < 20*time.Second }, upgradeHeadStart)
	// Tries that follow each other closely count as one.
	settled(t, func(since time.Duration) bool {
		return since < 70*time.Second && since%(15*time.Second) > 2*time.Second
	}, 70*time.Second+settledAfter)
	settled(t, func(time.Duration) bool { return true }, settleLimit)
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		if err := awaitSettled(ctx, func() bool { return false }); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a stopping server settled: %v", err)
		}
	})
}

func TestJobsWaitForTheStartToSettle(t *testing.T) {
	ran := make(chan struct{}, 1)
	job := func(context.Context) { ran <- struct{}{} }
	(&App{}).whenSettled(job)(t.Context()) // nothing to wait for
	<-ran

	a := &App{settled: make(chan struct{})}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	a.whenSettled(job)(stopped)
	select {
	case <-ran:
		t.Fatal("a job ran before the start had settled")
	default:
	}
	close(a.settled)
	a.whenSettled(job)(t.Context())
	<-ran
}
