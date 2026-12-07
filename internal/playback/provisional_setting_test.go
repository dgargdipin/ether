package playback

import (
	"context"
	"testing"
	"time"
)

// Cancelling the response while it waits for a confirmation ends it.
func TestCopyFromCancelWhileConfirming(t *testing.T) {
	src := &provisionalSource{early: 100, release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	_, _, w, done := startProvisionalCopy(t, src, ctx, 64<<10, false, newProvisionalGrant(nil))
	waitWritten(t, w, 100)
	cancel()
	select {
	case r := <-done:
		if r.n != 100 || r.rerr == nil {
			t.Fatalf("%+v", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled response kept waiting")
	}
}

// Only a direct response's first foreground read may be early: loopback,
// background and unmarked reads never ask for it.
func TestCopyFromProvisionalOnlyForMarkedForegroundReads(t *testing.T) {
	for _, tc := range []struct {
		name       string
		grant      *provisionalGrant
		background bool
	}{
		{"unmarked", nil, false},
		{"background", newProvisionalGrant(nil), true},
	} {
		src := &provisionalSource{early: 100, release: make(chan struct{})}
		_, _, _, done := startProvisionalCopy(t, src, context.Background(), 64<<10, tc.background, tc.grant)
		r := <-done
		if r.rerr != nil || r.werr != nil || r.n != 64<<10 || src.calls.Load() != 0 {
			t.Fatalf("%s: %+v, %d early reads", tc.name, r, src.calls.Load())
		}
	}
}
