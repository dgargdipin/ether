package debrid

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestHostBackoffEndsWhenTheHostAnswers(t *testing.T) {
	const host, other = "edge.example", "other.example"
	for _, tc := range []struct {
		name string
		do   func(b *hostBackoff, cancel context.CancelFunc) // two seconds into the wait
		want time.Duration
		err  error
	}{
		{"nothing happens", func(*hostBackoff, context.CancelFunc) {}, 16 * time.Second, nil},
		{"the host answers another request", func(b *hostBackoff, _ context.CancelFunc) { b.success(host) }, 2 * time.Second, nil},
		{"another host answers", func(b *hostBackoff, _ context.CancelFunc) { b.success(other) }, 16 * time.Second, nil},
		{"the request is cancelled", func(_ *hostBackoff, cancel context.CancelFunc) { cancel() }, 2 * time.Second, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newHostBackoff(nil)
				for range 6 {
					time.Sleep(time.Second)
					b.failure(host, time.Now())
				}
				b.failure(other, time.Now())
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				began := time.Now()
				type result struct {
					took time.Duration
					err  error
				}
				done := make(chan result, 2)
				for range cap(done) {
					go func() {
						err := b.wait(ctx, host)
						done <- result{time.Since(began), err}
					}()
				}
				time.Sleep(2 * time.Second)
				tc.do(b, cancel)
				for range cap(done) {
					if r := <-done; r.took != tc.want || !errors.Is(r.err, tc.err) {
						t.Errorf("waited %v, %v; want %v, %v", r.took, r.err, tc.want, tc.err)
					}
				}
			})
		})
	}

	// A host that fails again after it answered starts from the first step.
	synctest.Test(t, func(t *testing.T) {
		b := newHostBackoff(nil)
		for range 6 {
			time.Sleep(time.Second)
			b.failure(host, time.Now())
		}
		b.success(host)
		b.failure(host, time.Now())
		began := time.Now()
		if err := b.wait(t.Context(), host); err != nil || time.Since(began) != hostBackoffBase {
			t.Errorf("waited %v, %v; want %v", time.Since(began), err, hostBackoffBase)
		}
	})
}

// TestHostPauseGrowsOncePerRound: the pause doubles for each round of failures,
// not for each request that fails in it.
func TestHostPauseGrowsOncePerRound(t *testing.T) {
	type request struct{ began, failed time.Duration }
	const s = time.Second
	for _, tc := range []struct {
		name     string
		requests []request // in the order they fail
		want     time.Duration
	}{
		{"one", []request{{0, 10 * s}}, s / 2},
		{"one after the other", []request{{0, 10 * s}, {11 * s, 21 * s}, {22 * s, 32 * s}, {34 * s, 44 * s}}, 4 * s},
		{"four side by side", []request{{0, 10 * s}, {0, 10 * s}, {1 * s, 11 * s}, {9 * s, 12 * s}}, s / 2},
		{"two readers in turns", []request{{0, 10 * s}, {17 * s, 27 * s}, {20 * s, 30 * s}, {28 * s, 38 * s}, {32 * s, 42 * s}, {42 * s, 52 * s}}, 4 * s},
		{"no longer than the limit", func() (r []request) {
			for i := range time.Duration(12) {
				r = append(r, request{i * 60 * s, i*60*s + 10*s})
			}
			return r
		}(), hostBackoffMax},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newHostBackoff(nil)
				start := time.Now()
				for _, r := range tc.requests {
					time.Sleep(time.Until(start.Add(r.failed)))
					b.failure("edge.example", start.Add(r.began))
				}
				// Every failure still counts toward a host that is down.
				if got, want := b.down("edge.example"), len(tc.requests) >= hostDownAfter; got != want {
					t.Errorf("down %v, want %v", got, want)
				}
				began := time.Now()
				if err := b.wait(t.Context(), "edge.example"); err != nil || time.Since(began) != tc.want {
					t.Errorf("waited %v, %v; want %v", time.Since(began), err, tc.want)
				}
			})
		})
	}
}
