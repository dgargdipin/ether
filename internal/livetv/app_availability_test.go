package livetv

import (
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAppAvailabilityOffersLiveTVUntilViewerCheckCompletes(t *testing.T) {
	s := testService(t, Options{})
	ctx := core.WithLiveApp(t.Context(), "vela")
	viewer := &core.User{ID: 7}
	if visible, _ := s.AppAvailability(ctx, viewer); visible {
		t.Fatal("empty server advertised Live TV")
	}
	saveAccessChannels(t, s, "a")
	if err := s.SavePolicy(ctx, Policy{UserID: viewer.ID, Restricted: true}); err != nil {
		t.Fatal(err)
	}

	// Hold the worker so the first request always observes a cold cache.
	unblock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	defer release()
	s.appAvailability.work <- func() { <-unblock }
	if visible, archiveDays := s.AppAvailability(ctx, viewer); !visible || archiveDays != 0 {
		t.Fatalf("cold availability = %v, %d archive days", visible, archiveDays)
	}

	checked := make(chan struct{})
	s.appAvailability.work <- func() { close(checked) }
	release()
	select {
	case <-checked:
	case <-time.After(5 * time.Second):
		t.Fatal("viewer availability check did not finish")
	}
	if visible, _ := s.AppAvailability(ctx, viewer); visible {
		t.Fatal("Live TV remained advertised after confirming no visible channels")
	}
}
