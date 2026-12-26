package problems

import (
	"slices"
	"time"
)

// pendingSignals holds uncredited failures and the latest recovery for a
// subject. The recorder owns this state under recordMu.
type pendingSignals struct {
	samples   []Occurrence
	recovered time.Time
}

type signalTransition struct {
	pending pendingSignals
	newest  Occurrence
	credit  int
	// credited are the samples a crossed threshold credits at once, in the
	// order they arrived; each adds its own Play, device and title.
	credited                []Occurrence
	create, reopen, resolve bool
	history                 bool
}

// transition decides which samples qualify and how many have yet to be
// credited. An open incident credits each failure once, without retaining
// it for the next threshold. A recovery only clears samples it covers.
func transition(state pendingSignals, r *record, failure Occurrence, recovery time.Time) signalTransition {
	d := signalTransition{pending: state, newest: failure}
	if r != nil && r.ResolvedAt.After(d.pending.recovered) {
		d.pending.recovered = r.ResolvedAt
	}
	open := r != nil && r.Status == StatusOpen
	if !recovery.IsZero() {
		if recovery.After(d.pending.recovered) {
			d.pending.recovered = recovery
		}
		d.pending.samples = nil
		for _, sample := range state.samples {
			if sample.At.After(d.pending.recovered) {
				d.pending.samples = append(d.pending.samples, sample)
			}
		}
		d.resolve = open && !recovery.Before(r.LastSeen) && !recovery.Before(d.pending.recovered)
		return d
	}

	// Viewer reports are explicit submissions, independent of event ordering.
	if failure.Type != TypeViewerRelease && failure.At.Before(d.pending.recovered) {
		return d
	}
	d.credit = max(1, failure.Tally)
	if failure.threshold > 1 && !open {
		samples := append(append([]Occurrence(nil), state.samples...), failure)
		for _, sample := range samples {
			if sample.At.After(d.newest.At) {
				d.newest = sample
			}
		}
		d.pending.samples = samples[:0]
		for _, sample := range samples {
			if !sample.At.Before(d.pending.recovered) && d.newest.At.Sub(sample.At) < failure.window {
				d.pending.samples = append(d.pending.samples, sample)
			}
		}
		d.credit = len(d.pending.samples)
		if d.credit < failure.threshold {
			d.credit = 0
			return d
		}
		d.newest.Count = d.credit
		d.credited = slices.Clone(d.pending.samples)
	} else if r == nil {
		d.credit = max(1, failure.Count)
	}
	d.pending.samples = nil
	d.create = r == nil
	d.reopen = r != nil && !open
	return d
}

func (s *Service) savePending(k string, state pendingSignals) {
	if len(state.samples) == 0 && state.recovered.IsZero() {
		delete(s.pending, k)
		return
	}
	if _, present := s.pending[k]; !present && len(s.pending) >= maxPending {
		clear(s.pending)
	}
	s.pending[k] = state
}
