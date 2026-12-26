package cluster

import (
	"sync"
	"time"
)

// ClockStatus is an observation against the shared database clock, not an
// authority token. Uncertainty is the upper bound on the absolute offset.
type ClockStatus struct {
	ClockSkew         time.Duration `json:"clockSkewNs"`
	RTT               time.Duration `json:"rttNs"`
	Uncertainty       time.Duration `json:"uncertaintyNs"`
	Bound             time.Duration `json:"boundNs"`
	SampledAt         time.Time     `json:"sampledAt"`
	Ready             bool          `json:"ready"`
	Reason            string        `json:"reason,omitempty"`
	LastStep          time.Duration `json:"lastStepNs"`
	BoundKnown        bool          `json:"boundKnown"`
	SampleUnavailable bool          `json:"sampleUnavailable"`
}

// OffsetExceeds reports when even the closest end of the sampled range
// is outside limit. A slow or unavailable comparison cannot prove skew.
func (s ClockStatus) OffsetExceeds(limit time.Duration) bool {
	return !s.SampleUnavailable && !s.SampledAt.IsZero() &&
		absClock(s.ClockSkew)-s.RTT/2-time.Microsecond > limit
}

func (s ClockStatus) AdmissionIssue() string {
	switch {
	case s.Ready:
		return ""
	case s.SampleUnavailable || s.SampledAt.IsZero():
		return "clock_check_unavailable"
	case s.OffsetExceeds(s.Bound / 2):
		return "clock_skew"
	case s.Uncertainty > s.Bound/2:
		return "clock_check_uncertain"
	default:
		return "clock_check_pending"
	}
}

type clockGuard struct {
	mu                  sync.Mutex
	status              ClockStatus
	known               bool
	good                int
	wall, mono, receipt time.Time
	lastProbe           time.Time
	maxAge              time.Duration
}

func (c *clockGuard) setBound(bound time.Duration, known bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status.Bound == bound && c.known == known {
		return false
	}
	c.status.Bound = bound
	c.known = known
	c.status.Ready = false
	c.good = 0
	return true
}

func absClock(d time.Duration) time.Duration {
	if d == time.Duration(-1<<63) {
		return time.Duration(1<<63 - 1)
	}
	if d < 0 {
		return -d
	}
	return d
}

// observe detects steps independently of PostgreSQL availability. Wall samples
// explicitly discard monotonic data; mono samples retain it in production.
func (c *clockGuard) observe(wall, mono time.Time) time.Duration {
	var step time.Duration
	if !c.mono.IsZero() {
		step = wall.Round(0).Sub(c.wall.Round(0)) - mono.Sub(c.mono)
		if absClock(step) > max(time.Millisecond, min(10*time.Millisecond, c.status.Bound/10)) {
			c.status.LastStep = step
			// A small correction inside the existing per-node safety budget is
			// diagnostic, not loss of authority. Carry its estimated offset
			// forward until the next DB sample without inventing extra RTT.
			oldSkew := c.status.ClockSkew
			const maximum = time.Duration(1<<63 - 1)
			if absClock(oldSkew) > maximum-absClock(step) {
				c.status.Uncertainty = maximum
			} else {
				measurement := max(0, c.status.Uncertainty-absClock(oldSkew))
				c.status.ClockSkew += step
				if absClock(c.status.ClockSkew) > maximum-measurement {
					c.status.Uncertainty = maximum
				} else {
					c.status.Uncertainty = absClock(c.status.ClockSkew) + measurement
				}
			}
			if !c.known || c.status.Uncertainty > c.status.Bound/2 {
				c.status.Ready, c.good = false, 0
			}
		} else {
			step = 0
		}
	}
	c.wall, c.mono = wall, mono
	return step
}

func (c *clockGuard) sample(before, after, monoBefore, monoAfter, database time.Time, ok bool) (ClockStatus, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sampleLocked(before, after, monoBefore, monoAfter, database, monoAfter, ok)
}

func (c *clockGuard) sampleLocked(before, after, monoBefore, monoAfter, database, received time.Time, ok bool) (ClockStatus, time.Duration) {
	// A probe can finish before an admission sample but acquire this lock
	// later. Never rewind the last paired observation or restore stale proof.
	if (!c.mono.IsZero() && monoAfter.Before(c.mono)) || received.Before(c.lastProbe) {
		return c.snapshotLocked(c.mono), 0
	}
	c.lastProbe = received
	step := c.observe(after, monoAfter)
	rtt := received.Sub(monoBefore)
	// Report a step during the query too; the after-wall estimate and RTT
	// uncertainty below determine whether admission remains inside its budget.
	queryStep := after.Round(0).Sub(before.Round(0)) - monoAfter.Sub(monoBefore)
	if absClock(queryStep) > time.Millisecond {
		step = queryStep
		c.status.LastStep = step
	}
	if ok && rtt >= 0 {
		// Project the current wall back to the query midpoint using only
		// monotonic elapsed time. This includes any wall correction while
		// excluding the wait between receipt and acquiring the guard.
		midpoint := after.Round(0).Add(-monoAfter.Sub(monoBefore) + rtt/2)
		c.status.ClockSkew = midpoint.Sub(database)
		c.status.RTT = rtt
		skew := absClock(c.status.ClockSkew)
		const maximum = time.Duration(1<<63 - 1)
		if skew > maximum-rtt/2-time.Microsecond {
			c.status.Uncertainty = maximum
		} else {
			c.status.Uncertainty = skew + rtt/2 + time.Microsecond
		}
		c.status.SampledAt, c.receipt = after.Round(0).Add(-monoAfter.Sub(received)).UTC(), received
	}
	if !ok || rtt < 0 {
		c.receipt = time.Time{}
		c.status.Ready, c.good = false, 0
	} else {
		// Each node gets half the pairwise budget against the common DB reference.
		limit := c.status.Bound / 2
		if !c.known || c.status.Uncertainty > limit {
			c.status.Ready, c.good = false, 0
		} else if !c.status.Ready {
			if c.status.Uncertainty <= limit*4/5 {
				c.good++
			} else {
				c.good = 0
			}
			c.status.Ready = c.good >= 2
		}
	}
	return c.snapshotLocked(monoAfter), step
}
func (c *clockGuard) snapshot(sample func() (time.Time, time.Time)) (ClockStatus, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Capture and commit under the same lock, so concurrent admissions cannot
	// commit observations out of order after a scheduler pause.
	wall, mono := sample()
	step := c.observe(wall, mono)
	return c.snapshotLocked(mono), step
}
func (c *clockGuard) snapshotLocked(mono time.Time) ClockStatus {
	unavailable := c.receipt.IsZero() || mono.Sub(c.receipt) > c.maxAge
	if unavailable {
		c.status.Ready, c.good = false, 0
	}
	s := c.status
	s.BoundKnown, s.SampleUnavailable = c.known, unavailable
	if c.known {
		s.Reason = s.AdmissionIssue()
	}
	return s
}

// ClockStatus also checks for local wall steps at each authority admission,
// closing the interval between heartbeat samples without a database round trip.
func (p *Postgres) ClockStatus() ClockStatus {
	s, step := p.clock.snapshot(p.o.ClockSample)
	p.logClockStep(step)
	return s
}
func (p *Postgres) ClockReady() bool { return p.ClockStatus().Ready }
func (p *Postgres) logClockStep(step time.Duration) {
	if step != 0 {
		p.log.Warn("cluster: local wall clock stepped", "step", step, "reason", "clock_skew")
	}
}
