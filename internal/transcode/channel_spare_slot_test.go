package transcode

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

// Two guide previews starting at once with two encoders free: one gets its 4K
// picture, and the last encoder stays free for a movie.
func TestSpareEncoderIsClaimedOnce(t *testing.T) {
	m, _, _ := ledgerManager(32)
	m.cfg.MaxTranscodes = 4
	// A held slot also keeps hardware checks waiting in every other test.
	t.Cleanup(func() {
		vaapiCalibration.mu.Lock()
		defer vaapiCalibration.mu.Unlock()
		if vaapiCalibration.active != 0 {
			t.Errorf("%d encoders were not given back", vaapiCalibration.active)
		}
	})
	for range 2 {
		_, _, release, err := m.acquirePrioritySlotForGroup(t.Context(), SlotViewer, false, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
	}
	var got atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, _, release, err := m.acquireChannelSlot(t.Context(), EncoderRequest{KeepOneFree: true})
			switch {
			case err == nil:
				got.Add(1)
				t.Cleanup(release)
			case !errors.Is(err, ErrTooManyTranscodes):
				t.Errorf("refused with %v", err)
			}
		})
	}
	wg.Wait()
	if got.Load() != 1 || m.EncodingCount() != 3 {
		t.Fatalf("%d previews started, %d encoders in use", got.Load(), m.EncodingCount())
	}
	_, _, release, err := m.acquirePrioritySlotForGroup(t.Context(), SlotViewer, false, "")
	if err != nil {
		t.Fatalf("a movie did not get the last encoder: %v", err)
	}
	t.Cleanup(release)
}
