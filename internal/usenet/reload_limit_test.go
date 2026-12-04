package usenet

import (
	"errors"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func TestReloadCountsSocketsInHeldQuit(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	quitEntered, releaseQuit := make(chan struct{}, 3), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseQuit) })
	t.Cleanup(release)
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "QUIT" {
			select {
			case quitEntered <- struct{}{}:
			default:
			}
			<-releaseQuit
		}
		return nntptest.Fault{}
	})
	cfg := s.Provider("p", 3)
	f := newFetcher(t, []config.UsenetProvider{cfg}, Options{MinIdle: -1, KeepAlive: -1})
	if err := f.Warm(t.Context(), 3); err != nil {
		t.Fatal(err)
	}
	cfg.Connections = 2
	f.Update([]config.UsenetProvider{cfg})
	for range 3 {
		<-quitEntered
	}
	for _, connections := range []int{2, 3} {
		if connections != cfg.Connections {
			cfg.Connections = connections
			f.Update([]config.UsenetProvider{cfg})
		}
		p := poolFor(t, f, "p")
		for range 2 {
			p.mu.Lock()
			p.limit.hedgeReserved++
			p.mu.Unlock()
			c, err := p.dialHedge(t.Context())
			if c != nil {
				defer p.discard(c)
			}
			if !errors.Is(err, errAtLimit) {
				t.Errorf("pool size %d: dial during held QUIT = %v, want errAtLimit", connections, err)
			}
		}
	}
	if peak := s.Stats().MaxActive; peak != 3 {
		t.Fatalf("peak sockets during held QUIT = %d, want 3", peak)
	}

	release()
	if err := f.Warm(t.Context(), 3); err != nil {
		t.Fatal(err)
	}
	if peak := s.Stats().MaxActive; peak != 3 {
		t.Fatalf("peak sockets = %d, want 3", peak)
	}
}
