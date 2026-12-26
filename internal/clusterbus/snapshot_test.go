package clusterbus

import (
	"context"
	"sync"
	"testing"
)

type snapshotWaitContext struct {
	context.Context
	waiting chan<- struct{}
}

func (c snapshotWaitContext) Done() <-chan struct{} {
	select {
	case c.waiting <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestSnapshotSharesLoadWithoutOverwritingNewGeneration(t *testing.T) {
	var snapshot Snapshot[int]
	started := make(chan struct{})
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	type result struct {
		value int
		err   error
	}
	read := func(ctx context.Context, load func() (int, error)) <-chan result {
		out := make(chan result, 1)
		go func() {
			value, err := snapshot.Read(ctx, load)
			out <- result{value, err}
		}()
		return out
	}
	leader := read(t.Context(), func() (int, error) {
		close(started)
		<-release
		return 1, nil
	})
	<-started
	waiting := make(chan struct{}, 1)
	follower := read(snapshotWaitContext{Context: t.Context(), waiting: waiting}, func() (int, error) {
		return -1, nil
	})
	select {
	case <-waiting:
	case got := <-follower:
		t.Fatalf("second reader loaded separately: %+v", got)
	}

	snapshot.Invalidate()
	if got, err := snapshot.Read(t.Context(), func() (int, error) { return 2, nil }); err != nil || got != 2 {
		t.Fatalf("read after invalidation = %d, %v, want 2", got, err)
	}
	finish()
	for _, prior := range []<-chan result{leader, follower} {
		if got := <-prior; got.err != nil || got.value != 1 {
			t.Errorf("in-flight read = %+v, want the first generation", got)
		}
	}
	if got, ok := snapshot.Current(); !ok || got != 2 {
		t.Fatalf("cached generation after old read completes = %d, %v, want 2", got, ok)
	}
}
