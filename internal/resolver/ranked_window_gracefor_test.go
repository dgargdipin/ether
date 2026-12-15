package resolver

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// GraceFor lets a pair of candidates wait longer than the default grace: a
// ready backup does not overtake a slower lead until that longer grace ends.
func TestRankedWindowGraceForHoldsLeadLonger(t *testing.T) {
	run := func(t *testing.T, leadTakes time.Duration) (winner int) {
		synctest.Test(t, func(t *testing.T) {
			out := RunRankedWindow(context.Background(), RankedWindowConfig[int]{
				Count: 2,
				Grace: 2 * time.Second,
				GraceFor: func(lead, other int) time.Duration {
					return 8 * time.Second
				},
				Run: func(ctx context.Context, i int, _ bool) int {
					d := time.Duration(0)
					if i == 0 {
						d = leadTakes
					}
					select {
					case <-time.After(d):
					case <-ctx.Done():
					}
					return i
				},
				Succeeded: func(int) bool { return true },
			})
			winner = out.Winner
		})
		return
	}
	if w := run(t, 5*time.Second); w != 0 {
		t.Fatalf("slow lead: winner=%d, want lead", w)
	}
	if w := run(t, time.Hour); w != 1 {
		t.Fatalf("hung lead: winner=%d, want backup", w)
	}
}
