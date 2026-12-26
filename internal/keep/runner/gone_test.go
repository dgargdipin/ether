package runner

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// warnCount counts the warnings logged while a test runs.
type warnCount struct{ n atomic.Int32 }

func (w *warnCount) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }
func (w *warnCount) Handle(context.Context, slog.Record) error    { w.n.Add(1); return nil }
func (w *warnCount) WithAttrs([]slog.Attr) slog.Handler           { return w }
func (w *warnCount) WithGroup(string) slog.Handler                { return w }

func countWarnings(t *testing.T) *warnCount {
	w := &warnCount{}
	old := slog.Default()
	slog.SetDefault(slog.New(w))
	t.Cleanup(func() { slog.SetDefault(old) })
	return w
}

// A due job that leaves the due index between the walk and its claim (an
// Unkeep removes it, an owner Retry supersedes it) is not work the turn
// left: no warning, no retry, no timer, nothing at rest afterwards, whether
// the change wakes this runner or comes from another node. A job that
// changed but is still due is still a refusal: one warning, the first row
// retry, then it runs.
func TestGoneBetweenWalkAndClaim(t *testing.T) {
	unkeep := func(h *harness, s *keep.Store, j keep.Job) {
		must(s.RemoveReason(h.t.Context(), j.KeepID, reason))
	}
	supersede := func(h *harness, s *keep.Store, j keep.Job) {
		must(s.SupersedeJob(h.t.Context(), must(h.view.Job(h.t.Context(), j.ID)), keep.JobRetry))
	}
	touch := func(h *harness, s *keep.Store, j keep.Job) {
		must(s.UpdateJob(h.t.Context(), must(h.view.Job(h.t.Context(), j.ID))))
	}
	for _, tc := range []struct {
		name   string
		wake   bool // the change goes through the runner's store and wakes it
		change func(*harness, *keep.Store, keep.Job)
		runs   int  // steps run after the change: the successor, or the job itself
		left   bool // the change leaves the job due: a refusal
	}{
		{"unkeep from another node", false, unkeep, 0, false},
		{"unkeep with a wake", true, unkeep, 0, false},
		{"retry from another node", false, supersede, 1, false},
		{"retry with a wake", true, supersede, 1, false},
		{"changed, still due", false, touch, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warnings := countWarnings(t)
			h := newHarness(t)
			j := h.job(1, keep.Job{})
			var armed []sleep
			h.onSleep = func(s sleep) {
				if s.armed {
					armed = append(armed, s)
				}
			}
			changed := false
			h.at("claim", func() {
				if !changed {
					changed = true
					s := h.other
					if tc.wake {
						s = h.s
					}
					tc.change(h, s, j)
				}
			})
			h.start()
			s := h.settle()
			if tc.left {
				if !s.armed || s.wait != 30*time.Second || warnings.n.Load() != 1 {
					t.Fatalf("slept %+v after %d warnings, want the first row retry and one warning", s, warnings.n.Load())
				}
				h.elapse(s)
				s = h.settle()
				armed = nil
			}
			if s.armed || len(armed) > 0 {
				t.Fatalf("armed %+v, %+v; want no timer", s, armed)
			}
			if !tc.left && warnings.n.Load() != 0 {
				t.Fatalf("%d warnings, want none", warnings.n.Load())
			}
			ran := 0
			h.mu.Lock()
			for _, n := range h.visits {
				ran += n
			}
			h.mu.Unlock()
			if !changed || ran != tc.runs {
				t.Fatalf("changed %v, ran %d steps, want %d", changed, ran, tc.runs)
			}
			h.quiet(s)
		})
	}
}
