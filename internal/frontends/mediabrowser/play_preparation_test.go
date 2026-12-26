package mediabrowser

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestPlayPreparationsWaitIsBoundedAndNeverDrops(t *testing.T) {
	plays := &playPreparations{}
	if waited, deferred := plays.waitIdle(context.Background(), time.Second); deferred || waited != 0 {
		t.Fatalf("idle wait: %v %v", waited, deferred)
	}
	end := plays.begin()
	endOther := plays.begin()
	released := make(chan time.Duration, 1)
	go func() {
		waited, deferred := plays.waitIdle(context.Background(), 5*time.Second)
		if !deferred {
			waited = -1
		}
		released <- waited
	}()
	end()
	end() // a second call is a no-op
	select {
	case <-released:
		t.Fatal("released while a preparation still runs")
	case <-time.After(30 * time.Millisecond):
	}
	endOther()
	// Released when the last preparation ends; a wait that is never
	// released fails on the test timeout, not on a wall-clock budget.
	if waited := <-released; waited < 0 {
		t.Fatal("wait not reported as deferred")
	}

	stuck := plays.begin()
	defer stuck()
	// stuck never ends, so this returns only through its own limit.
	if _, deferred := plays.waitIdle(context.Background(), 20*time.Millisecond); !deferred {
		t.Fatal("bounded wait did not return at its limit")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, deferred := plays.waitIdle(ctx, time.Hour); !deferred {
		t.Fatal("cancelled wait")
	}
	var nilPlays *playPreparations
	nilPlays.begin()()
	if _, deferred := nilPlays.waitIdle(context.Background(), time.Second); deferred {
		t.Fatal("nil tracker waited")
	}
}

func TestPlayPreparationsConcurrent(t *testing.T) {
	plays := &playPreparations{}
	var wg sync.WaitGroup
	for n := 0; n < 32; n++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			end := plays.begin()
			time.Sleep(time.Millisecond)
			end()
		}()
		go func() {
			defer wg.Done()
			plays.waitIdle(context.Background(), 50*time.Millisecond)
		}()
	}
	wg.Wait()
	if _, deferred := plays.waitIdle(context.Background(), time.Second); deferred {
		t.Fatal("preparations left running")
	}
}

type recordingHomeStore struct {
	mu    sync.Mutex
	saves []string
}

func (s *recordingHomeStore) LoadPersonalHome(context.Context, string, int64, string) ([]byte, error) {
	return nil, nil
}
func (s *recordingHomeStore) SavePersonalHome(_ context.Context, _ string, _ int64, _ string, body []byte) error {
	s.mu.Lock()
	s.saves = append(s.saves, string(body))
	s.mu.Unlock()
	return nil
}
func (s *recordingHomeStore) PersonalHomeViewers(context.Context) ([]frontend.Viewer, error) {
	return nil, nil
}
func (s *recordingHomeStore) saved() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.saves...)
}

// A background save of a viewer's library list waits for a running play
// start, then writes; a newer list saved meanwhile is never overwritten.
func TestPersonalHomeSaveDefersBehindPlayStart(t *testing.T) {
	store := &recordingHomeStore{}
	plays := &playPreparations{}
	i := &instance{protocol: "jellyfin", life: context.Background(), plays: plays, host: frontend.Host{PersonalHomes: store}}
	viewer := &frontend.Viewer{ID: 1}
	cfg := i.personalConfig()
	first := []personalShelf{{number: 1, wireID: "first", name: "First"}}

	end := plays.begin()
	save := i.cachePersonalIdentities("k", personalHomeStamp{policy: 1}, cfg, viewer, first)
	if save == nil {
		t.Fatal("no save")
	}
	done := make(chan struct{})
	go func() {
		i.savePersonalIdentitiesAfterPlays(context.Background(), save)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("saved during a play start")
	case <-time.After(30 * time.Millisecond):
	}
	if len(store.saved()) != 0 {
		t.Fatal("wrote during a play start")
	}
	end()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deferred save never ran")
	}
	if saves := store.saved(); len(saves) != 1 || !strings.Contains(saves[0], "first") {
		t.Fatalf("saves %v", saves)
	}

	end = plays.begin()
	stale := i.cachePersonalIdentities("k", personalHomeStamp{policy: 1}, cfg, viewer, first)
	staleDone := make(chan struct{})
	go func() {
		i.savePersonalIdentitiesAfterPlays(context.Background(), stale)
		close(staleDone)
	}()
	i.storePersonalIdentities("k", personalHomeStamp{policy: 2}, cfg, viewer, []personalShelf{{number: 2, wireID: "second", name: "Second"}})
	end()
	<-staleDone
	saves := store.saved()
	if len(saves) != 2 || !strings.Contains(saves[1], "second") {
		t.Fatalf("a deferred older list overwrote the newer one: %v", saves)
	}
}
