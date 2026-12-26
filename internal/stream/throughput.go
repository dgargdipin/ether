package stream

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	throughputSample   = time.Second
	throughputLow      = 9 * time.Second
	predictiveRunway   = 4 * time.Second
	throughputRecovery = 40 * time.Second
	criticalRunway     = 2 * time.Second
	assistEvaluation   = 6 * time.Second
	assistCooldown     = time.Minute
	assistMinimumGain  = 1.15
)

type playbackThroughput struct {
	mu        sync.Mutex
	borrowing atomic.Bool // read by the existing concurrency governor

	cursor *cursor
	demand core.UsenetPlaybackDemand
	epoch  uint64

	at         time.Time
	delivery   core.SourceDelivery
	buffer     int64
	rate       float64
	need       float64
	lowSince   time.Time
	lowBuffer  int64
	goodSince  time.Time
	trialSince time.Time

	active  bool
	request uint64
	first   time.Time
	primary string
	backups map[string]struct{}

	before        float64
	tier          core.UsenetAssistTier
	evaluateSince time.Time
	evaluateFrom  core.SourceDelivery
	cooldownUntil time.Time
}

func (s *source) observeThroughputRead(ctx context.Context, c *cursor, jump bool) {
	demand := core.UsenetPlaybackDemandFrom(ctx)
	if c == nil || demand.Report == nil || s.playRate.Load() <= 0 || core.IsBackgroundCheck(ctx) {
		return
	}
	t := &s.throughput
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cursor != c || jump {
		t.cursor = c
		t.epoch++
		t.at = time.Time{}
		t.active = false
		t.borrowing.Store(false)
		t.first, t.trialSince = time.Time{}, time.Time{}
		t.evaluateSince = time.Time{}
		t.backups = nil
	}
	t.demand = demand
	s.sampleThroughput(t, time.Now())
}

func (s *source) throughputRoute(c *cursor, prio core.Priority) core.UsenetThroughputRoute {
	t := &s.throughput
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	route := core.UsenetThroughputRoute{
		PrimaryOnly: func() bool {
			t.mu.Lock()
			defer t.mu.Unlock()
			return time.Now().Before(t.cooldownUntil)
		},
	}
	if t.cursor != c || s.ctx.Err() != nil || !s.sampleThroughput(t, now) || !t.active || !t.trialSince.IsZero() {
		return route
	}
	t.request++
	// Leave alternating requests on ordinary primary-first routing. Requests
	// on both lanes can still spill normally when their first pool is busy.
	if t.request%2 == 0 {
		return route
	}
	epoch := t.epoch
	// Metered help always needs a full low window and critical live runway.
	// After a tier starts, give it time to prove its effect before escalating.
	critical := float64(t.buffer) <= t.need/adaptiveHeadroom*criticalRunway.Seconds()
	lowWindow := !t.lowSince.IsZero() && now.Sub(t.lowSince) >= throughputLow
	starting := t.first.IsZero()
	escalate := !starting && lowWindow && now.Sub(t.first) >= throughputLow
	route.PreferBackup = true
	route.Starting = starting
	route.AllowBackfill = (!starting && t.tier >= core.UsenetAssistBackfill) ||
		(escalate && t.evaluateSince.IsZero())
	route.AllowBlock = prio == core.PriorityLive && critical &&
		lowWindow && (starting || t.tier == core.UsenetAssistMetered || (escalate && t.evaluateSince.IsZero()))
	route.UseBackup = func(primary, backup string, tier core.UsenetAssistTier) bool {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.epoch != epoch || !t.active || !t.trialSince.IsZero() || s.ctx.Err() != nil ||
			(tier > t.tier && !t.first.IsZero() && (starting || !t.evaluateSince.IsZero())) {
			return false
		}
		if t.first.IsZero() || tier > t.tier {
			at := time.Now()
			if t.first.IsZero() {
				t.first = at
				t.demand.Report(core.UsenetThroughputEvent{Delivered: t.rate, Needed: t.need})
			} else {
				t.before = t.rate
			}
			t.tier = tier
			t.evaluateSince, t.evaluateFrom = at, s.meter.snapshot()
		}
		if t.backups == nil {
			t.backups = make(map[string]struct{})
		}
		if _, seen := t.backups[backup]; seen {
			return true
		}
		// Bound names even across provider configuration reloads.
		if len(t.backups) >= maxAdaptiveParallel {
			return true
		}
		t.backups[backup] = struct{}{}
		t.primary = primary
		s.e.log.Info("Usenet playback added a backup provider", "primary", primary, "backup", backup,
			"delivered_bytes_per_second", t.rate, "needed_bytes_per_second", t.need)
		return true
	}
	return route
}

// sampleThroughput runs on existing playback reads and article dispatch. The
// caller holds t.mu. A busy window distinguishes slow supply from a viewer or
// encoder that has stopped asking for bytes.
func (s *source) sampleThroughput(t *playbackThroughput, now time.Time) bool {
	s.mu.Lock()
	c := t.cursor
	present := false
	for _, current := range s.cursors {
		present = present || current == c
	}
	if s.closed || !present || now.Sub(c.used) > activeStreamWindow {
		s.mu.Unlock()
		return false
	}
	off, window := c.requestBegin, c.window
	s.mu.Unlock()

	elapsed := now.Sub(t.at)
	if elapsed < throughputSample {
		return true
	}
	delivered := s.meter.snapshot()
	buffer := s.contiguousHotAhead(off, window)
	need := float64(s.playRate.Load()) * adaptiveHeadroom
	if t.demand.EncoderSpeed != nil {
		need *= max(1, t.demand.EncoderSpeed())
	}
	busy := delivered.Busy - t.delivery.Busy
	var rate float64
	if busy > 0 {
		rate = float64(delivered.Bytes-t.delivery.Bytes) / busy.Seconds()
	}
	s.evaluateThroughputAssist(t, now, delivered, need,
		elapsed <= 3*throughputSample && busy >= elapsed/2 && off+window < s.plan.size)
	switch {
	case now.Before(t.cooldownUntil):
		t.lowSince, t.goodSince, t.trialSince = time.Time{}, time.Time{}, time.Time{}
	case t.at.IsZero() || elapsed > 3*throughputSample || off+window >= s.plan.size || busy <= 0:
		t.lowSince, t.goodSince, t.trialSince = time.Time{}, time.Time{}, time.Time{}
	case rate < need && busy >= elapsed/2:
		t.goodSince, t.trialSince = time.Time{}, time.Time{}
		if t.lowSince.IsZero() {
			t.lowSince, t.lowBuffer = t.at, t.buffer
		}
		t.lowBuffer = max(t.lowBuffer, t.buffer)
		remaining := throughputLow - now.Sub(t.lowSince)
		drain := need/adaptiveHeadroom - rate
		runningOut := drain > 0 && float64(buffer)/drain < max(remaining, predictiveRunway).Seconds()
		if !t.active && buffer < t.lowBuffer && buffer <= t.buffer && (remaining <= 0 || runningOut) {
			t.active = true
			t.before = rate
			t.tier = core.UsenetAssistRegular
		}
	case rate >= need:
		t.lowSince = time.Time{}
		if t.goodSince.IsZero() {
			t.goodSince = t.at
		}
		// Try ordinary priority during the second half of the cooldown.
		// Otherwise the combined rate of two providers can falsely declare
		// that a still-slow primary recovered and cause a repeating stall.
		runway := min(float64(window)/2, need/adaptiveHeadroom*criticalRunway.Seconds())
		if t.active && float64(buffer) < runway {
			t.goodSince, t.trialSince = now, time.Time{}
		} else if t.active && t.evaluateSince.IsZero() && t.trialSince.IsZero() && now.Sub(t.goodSince) >= throughputRecovery/2 {
			t.trialSince = now
			t.epoch++
		}
		if !t.trialSince.IsZero() && now.Sub(t.trialSince) >= throughputRecovery/2 && buffer >= t.buffer {
			t.active = false
			t.epoch++
			if !t.first.IsZero() {
				backups := make([]string, 0, len(t.backups))
				for name := range t.backups {
					backups = append(backups, name)
				}
				slices.Sort(backups)
				s.e.log.Info("Usenet playback returned to its primary provider", "primary", t.primary, "backups", backups,
					"delivered_bytes_per_second", rate, "needed_bytes_per_second", need)
				t.demand.Report(core.UsenetThroughputEvent{Recovered: true, Delivered: rate, Needed: need})
			}
			t.first, t.trialSince = time.Time{}, time.Time{}
			t.backups = nil
		}
	default:
		t.lowSince, t.goodSince, t.trialSince = time.Time{}, time.Time{}, time.Time{}
	}
	t.borrowing.Store(t.active && t.trialSince.IsZero())
	t.at, t.delivery, t.buffer, t.rate, t.need = now, delivered, buffer, rate, need
	return true
}

func (s *source) evaluateThroughputAssist(t *playbackThroughput, now time.Time, delivered core.SourceDelivery, need float64, busy bool) {
	if t.evaluateSince.IsZero() {
		return
	}
	if !busy {
		t.evaluateSince, t.evaluateFrom = now, delivered
		return
	}
	if now.Sub(t.evaluateSince) < assistEvaluation {
		return
	}
	busyTime := delivered.Busy - t.evaluateFrom.Busy
	if busyTime < now.Sub(t.evaluateSince)/2 {
		t.evaluateSince, t.evaluateFrom = now, delivered
		return
	}
	after := float64(delivered.Bytes-t.evaluateFrom.Bytes) / busyTime.Seconds()
	t.evaluateSince = time.Time{}
	if after > 0 && after >= t.before*assistMinimumGain {
		return
	}
	t.active = false
	t.cooldownUntil = now.Add(assistCooldown)
	t.epoch++
	t.first, t.backups = time.Time{}, nil
	t.borrowing.Store(false)
	s.e.log.Info("Usenet playback backup providers did not improve delivery", "primary", t.primary,
		"before_bytes_per_second", t.before, "after_bytes_per_second", after)
	t.demand.Report(core.UsenetThroughputEvent{
		Ineffective: true, DeliveredBefore: t.before, Delivered: after, Needed: need,
	})
}

// Count actual completed contiguous bytes. The scheduler's frontier also
// includes pending requests, so it cannot tell whether the buffer drained.
func (s *source) contiguousHotAhead(off, window int64) int64 {
	var buffered int64
	lay := s.plan.layout()
	for _, pc := range lay.pieces(off, window) {
		if s.plan.uniformRAR && (!s.plan.isVerified(pc.vol) || s.plan.layout() != lay) {
			break
		}
		pf := s.plan.vols[pc.vol]
		next := pc.off
		for _, i := range pf.slotsFor(pc.off, pc.n) {
			begin, end, _ := pf.rangeOf(i)
			if end <= next {
				continue
			}
			if begin > next || !s.e.hot.has(segKey{s.rel.digest, pf.cacheSlot(i)}) {
				return buffered
			}
			limit := min(end, pc.off+pc.n)
			buffered += limit - next
			next = limit
			if next == pc.off+pc.n {
				break
			}
		}
		if next < pc.off+pc.n {
			break
		}
	}
	return buffered
}
