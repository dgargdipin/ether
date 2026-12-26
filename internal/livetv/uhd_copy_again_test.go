package livetv

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A 4K copy that stalls on air comes back unless an ordinary copy can take over.
// One that never works is not opened again and again.
func TestStalledUHDCopyComesBack(t *testing.T) {
	stall := errors.New("decoder stalled")
	setup := func(t *testing.T, pb *openingPlayback) (*scheduleBroadcastPlanner, broadcastPlan) {
		f := transcode.RawFormat{Width: 3840, Height: 2160, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "nv12"}
		runner := &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
			return &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, nil
		}}
		c := testChannel()
		p := &scheduleBroadcastPlanner{s: testService(t, Options{Playback: pb, Now: time.Now}), channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 3000}
		if _, err := p.s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		return p, p.programme(Programme{ID: "film", ChannelID: c.ID, Start: time.Now().Add(-time.Minute), End: time.Now().Add(time.Hour), Item: c.Items[0]})
	}
	// air opens the film as the channel does, up to a deadline.
	air := func(t *testing.T, p *scheduleBroadcastPlanner, plan broadcastPlan, limit time.Duration) string {
		for end := time.Now().Add(limit); time.Now().Before(end); {
			d, release, err := plan.open(t.Context())
			if err == nil {
				d.Close()
				release()
				return p.sourceStateLocked(plan.id).release
			}
			time.Sleep(time.Until(plan.failed(err)))
		}
		return ""
	}
	t.Run("the only copy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, plan := setup(t, &openingPlayback{known: true, uhd: time.Second, noOrdinary: true})
			opened := 0
			for start := time.Now(); time.Since(start) < 5*time.Minute; opened++ {
				limit := 2 * time.Second // the first time at once
				if opened > 1 {
					limit = time.Minute
				}
				if got := air(t, p, plan, limit); got != "uhd" {
					t.Fatalf("try %d: opened %q, want the film's 4K copy", opened+1, got)
				}
				time.Sleep(time.Until(plan.failed(stall)))
			}
			if opened > 25 {
				t.Errorf("opened a copy that never works %d times in five minutes", opened)
			}
		})
	})
	t.Run("with an ordinary copy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, plan := setup(t, &openingPlayback{known: true, uhd: time.Second, ordinary: 3 * time.Second})
			for i, want := range []string{"uhd", "ordinary"} {
				if got := air(t, p, plan, 10*time.Second); got != want {
					t.Fatalf("try %d: opened %q, want %q", i+1, got, want)
				}
				time.Sleep(time.Until(plan.failed(stall)))
			}
		})
	})
}
