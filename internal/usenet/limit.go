package usenet

import (
	"context"
	"errors"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// Server-side connection limits are learned, never configured. A refusal
// (400/502 greeting, or 481/482 naming connections) caps the pool:
//
//   - When the server states its limit N ("connection limit (N)", "max N
//     connections"), the pool never runs above N minus one connection,
//     leaving room for sockets the server is still tearing
//     down. That ceiling only ever goes down for the life of the pool.
//   - When no limit is stated, the pool caps at the peak established
//     count across overlapping dials. It widens by one connection per step
//     while requests succeed, until another refusal or the configured count
//     (or ceiling) is reached.
//   - A widened level the server refuses again backs the step off: 5s,
//     10s, 20s, ... up to 5 minutes, so a pool held at its real limit by
//     sustained demand does not spend a refused handshake every few seconds
//     (some providers ban addresses that keep exceeding their limit). The
//     step drops back to 5s once a level holds: more established connections
//     than the refused level complete a command. Time alone does not reset
//     it: a widened level no dial exercised proves nothing, and resetting on
//     it would let the step oscillate instead of growing.
//
// A refusal shortly after Ether itself closed a socket (a cancelled fetch
// closes its connection) is the server still counting that socket, not a
// limit: the dial is retried after a short pause instead.
//
// Failed handshakes pace the next dial on this pool: refusals by a fixed
// pause, other failures exponentially (until the circuit breaker takes
// over). Dials are never limited in number and never paced before a failure,
// so parallel cold connections keep first frame fast.
//
// The learned state lives in memory only. A fresh process relearns it with
// a single refusal, while a persisted cap could strand capacity long after
// the owner upgraded the account or another client stopped sharing it.

// limitTiming holds the learning and pacing intervals. Zero fields take the
// defaults below; tests shorten them.
type limitTiming struct {
	widen         time.Duration // one more connection per step after a refusal
	widenMax      time.Duration // longest step after repeated refusals at a level
	teardownGrace time.Duration // refusals this soon after a local close are not limits
	refusalPause  time.Duration // dial pause after a refusal
	backoffMin    time.Duration // dial pause after a first failed handshake, doubling
	backoffMax    time.Duration

	teardownNow func() time.Time // optional clock for recent close accounting
}

const (
	defaultLimitWiden    = 5 * time.Second
	defaultLimitWidenMax = 5 * time.Minute
	defaultTeardownGrace = 2 * time.Second
	defaultRefusalPause  = 500 * time.Millisecond
	defaultDialBackoff   = 500 * time.Millisecond
	defaultDialBackoffMx = time.Minute
)

func (t *limitTiming) withDefaults() {
	if t.widen <= 0 {
		t.widen = defaultLimitWiden
	}
	if t.widenMax < t.widen {
		t.widenMax = max(defaultLimitWidenMax, t.widen)
	}
	if t.teardownGrace <= 0 {
		t.teardownGrace = defaultTeardownGrace
	}
	if t.refusalPause <= 0 {
		t.refusalPause = defaultRefusalPause
	}
	if t.backoffMin <= 0 {
		t.backoffMin = defaultDialBackoff
	}
	if t.backoffMax < t.backoffMin {
		t.backoffMax = max(defaultDialBackoffMx, t.backoffMin)
	}
}

func (t *limitTiming) teardownTime(now time.Time) time.Time {
	if t.teardownNow != nil {
		return t.teardownNow()
	}
	return now
}

// connLimit is a pool's learned limit and dial pacing (guarded by pool.mu).
type connLimit struct {
	stated          int       // limit the server stated in a refusal; 0 = never stated
	ceiling         int       // stated minus headroom, only ever lowered; 0 = none
	cap             int       // throttle at what the server carried; 0 = none
	widenAt         time.Time // next one-connection step of cap
	widenStep       time.Duration
	refusedAt       int       // connections the server carried at the last refusal
	probed          bool      // cap widened since the last refusal
	dialing         int       // unfinished dial attempts (counted in pool.live)
	dialPeak        int       // peak established sockets across the overlapping attempts
	widenGeneration uint64    // advances whenever a success widens the cap
	dialFails       int       // consecutive failed handshakes (not refusals)
	dialAfter       time.Time // no new handshake starts before this

	// Teardown grace: sockets Ether closed within teardownGrace, each
	// excusing at most two refusals (the redial and its retry), so constant
	// local closes cannot hide a real limit. A sliding window avoids dropping
	// recent closes when an older window rolls over, and lets hedges account
	// for sockets the server may still be tearing down.
	lastClose    time.Time
	closing      int           // sockets currently executing Close/Quit before TCP teardown completes
	closeWake    chan struct{} // closed and cleared whenever a closing socket finishes
	recentCloses []recentClose

	// Speculative hedge dial accounting (guarded by pool.mu).
	hedgeReserved  int       // admitted hedges not yet holding or dialing a socket
	activeHedges   int       // hedges currently in flight on this pool
	hedgeDialAfter time.Time // no new hedge dial starts before this
}

type recentClose struct {
	at          time.Time
	excusesLeft int
}

// connLimitPatterns find a stated connection limit in refusal text.
var connLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)connection\s+limit\s*(?:of|is|=|:)?\s*\(?\s*(\d+)`),
	regexp.MustCompile(`(?i)too\s+many\s+(?:connections|sessions)\s*\(\s*(\d+)\s*\)`),
	regexp.MustCompile(`(?i)max(?:imum)?\s+(?:of\s+)?(\d+)\s+(?:\w+\s+){0,2}(?:connections|sessions)`),
	regexp.MustCompile(`(?i)(?:connections|sessions)\s+(?:limit|max(?:imum)?)\s*(?:of|is|=|:)?\s*\(?\s*(\d+)`),
	regexp.MustCompile(`(?i)limit(?:ed)?\s+(?:of|to)\s+(\d+)\s+(?:\w+\s+){0,2}(?:connections|sessions)`),
	regexp.MustCompile(`(?i)(\d+)\s+(?:\w+\s+){0,2}(?:connections|sessions)\s+(?:allowed|permitted|max(?:imum)?)`),
}

// parseConnLimit returns the connection limit stated in msg, or 0.
func parseConnLimit(msg string) int {
	for _, re := range connLimitPatterns {
		m := re.FindStringSubmatch(msg)
		if m == nil {
			continue
		}
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && n <= 10_000 {
			return n
		}
	}
	return 0
}

// statedConnLimit extracts a stated limit from a refusal error chain.
func statedConnLimit(err error) int {
	var pe *ProtocolError
	if errors.As(err, &pe) {
		return parseConnLimit(pe.Msg)
	}
	return 0
}

// isIPLimitErr reports a refusal caused by another IP address holding the
// account. Shrinking this pool's socket count cannot clear an IP-sharing lock,
// so the provider must enter connect backoff instead of reporting healthy.
func isIPLimitErr(err error) bool {
	if err == nil {
		return false
	}
	var pe *ProtocolError
	if errors.As(err, &pe) {
		return strings.Contains(strings.ToLower(pe.Msg), "ip address")
	}
	return strings.Contains(strings.ToLower(err.Error()), "ip address")
}

// limitCeiling is the most connections Ether runs against a stated limit.
func limitCeiling(stated int) int {
	return max(1, stated-1)
}

// effectiveLocked is the connection count the semaphore runs at: the target,
// lowered by a learned ceiling and an unknown-limit cap. p.mu must be held.
func (p *pool) effectiveLocked() int {
	n := p.targetLocked()
	if c := p.limit.ceiling; c > 0 {
		n = min(n, c)
	}
	if c := p.limit.cap; c > 0 {
		n = min(n, c)
	}
	return max(n, 1)
}

// limitedLocked reports that the server holds this pool below its target.
func (p *pool) limitedLocked() bool {
	return p.effectiveLocked() < p.targetLocked()
}

// applySize resizes the semaphore to the effective size. resizeMu orders
// concurrent resizes so the last computed size is the one applied.
func (p *pool) applySize() (int, bool) {
	p.resizeMu.Lock()
	defer p.resizeMu.Unlock()
	p.mu.Lock()
	n, fraction := p.effectiveLocked(), p.prefetchFraction
	p.mu.Unlock()
	changed := p.sem.setSize(n, fraction)
	if changed {
		p.sockets.mu.Lock()
		p.sockets.signalLocked()
		p.sockets.mu.Unlock()
	}
	return n, changed
}

// noteClose records that Ether closed n of this pool's sockets.
func (p *pool) noteClose(n int) {
	p.mu.Lock()
	p.noteCloseLocked(n)
	p.mu.Unlock()
}

// pruneClosesLocked drops recent close entries older than teardownGrace.
// p.mu must be held.
func (p *pool) pruneClosesLocked(now time.Time) {
	l := &p.limit
	if l.lastClose.IsZero() {
		l.recentCloses = nil
		return
	}
	grace := p.o.limits.teardownGrace
	cut := 0
	for cut < len(l.recentCloses) && now.Sub(l.recentCloses[cut].at) >= grace {
		cut++
	}
	if cut > 0 {
		copy(l.recentCloses, l.recentCloses[cut:])
		clear(l.recentCloses[len(l.recentCloses)-cut:])
		l.recentCloses = l.recentCloses[:len(l.recentCloses)-cut]
	}
}

// closingLocked reports how many sockets are still closing (in Quit/Close) or
// were closed within teardownGrace and may still count against the server's
// connection limit. p.mu must be held.
func (p *pool) closingLocked(now time.Time) int {
	p.pruneClosesLocked(p.o.limits.teardownTime(now))
	return p.limit.closing + len(p.limit.recentCloses)
}

// isTemporaryHedgeCapacityRefusal reports a transient connection-capacity
// refusal on a speculative hedge (excluding simultaneous-IP locks, stated
// connection limits, and general 400/502 service outages).
func isTemporaryHedgeCapacityRefusal(err error, established int) bool {
	return established > 0 && !isIPLimitErr(err) && statedConnLimit(err) == 0 &&
		isHedgeCapacityReply(err)
}

func isHedgeCapacityReply(err error) bool {
	if !errors.Is(err, ErrServiceUnavailable) || isDialOutageReply(err) {
		return false
	}
	var pe *ProtocolError
	if !errors.As(err, &pe) {
		return errors.Is(err, ErrConnectionLimit)
	}
	msg := strings.ToLower(pe.Msg)
	return strings.Contains(msg, "too many connections") ||
		strings.Contains(msg, "too many sessions") ||
		strings.Contains(msg, "connection limit") ||
		strings.Contains(msg, "session limit") ||
		strings.Contains(msg, "max connections") ||
		strings.Contains(msg, "maximum number of connections") ||
		strings.Contains(msg, "no free connection") ||
		strings.Contains(msg, "connections in use")
}

func isDialOutageReply(err error) bool {
	var pe *ProtocolError
	if !errors.As(err, &pe) || (pe.Code != 400 && pe.Code != 502) {
		return false
	}
	msg := strings.ToLower(pe.Msg)
	return strings.Contains(msg, "maintenance") || strings.Contains(msg, "disabled") ||
		strings.Contains(msg, "unavailable") || strings.Contains(msg, "shutting down")
}

// noteCloseLocked is noteClose with p.mu held.
func (p *pool) noteCloseLocked(n int) {
	if n <= 0 {
		return
	}
	now := p.o.limits.teardownTime(time.Now())
	p.pruneClosesLocked(now)
	l := &p.limit
	l.lastClose = now
	maxEntries := max(p.size*2, 256)
	for range n {
		if len(l.recentCloses) >= maxEntries {
			copy(l.recentCloses, l.recentCloses[1:])
			l.recentCloses[len(l.recentCloses)-1] = recentClose{at: now, excusesLeft: 2}
		} else {
			l.recentCloses = append(l.recentCloses, recentClose{at: now, excusesLeft: 2})
		}
	}
}

// teardownLocked reports whether a refusal now is excused as the server
// still tearing down a socket Ether closed, and consumes the excuse.
// p.mu must be held.
func (p *pool) teardownLocked(now time.Time) bool {
	p.pruneClosesLocked(now)
	l := &p.limit
	if l.lastClose.IsZero() || now.Sub(l.lastClose) >= p.o.limits.teardownGrace {
		return false
	}
	for i := range l.recentCloses {
		if l.recentCloses[i].excusesLeft > 0 {
			l.recentCloses[i].excusesLeft--
			return true
		}
	}
	return false
}

// hedgeRefused handles a capacity refusal on a speculative hedge dial. Unlike
// primary dials, a hedge refusal never lowers the learned connection limit or
// trips the breaker; it only pauses further hedge dials briefly.
func (p *pool) hedgeRefused() {
	t := &p.o.limits
	now := time.Now()
	pause := max(t.refusalPause, t.teardownGrace)
	p.mu.Lock()
	p.limit.hedgeDialAfter = later(p.limit.hedgeDialAfter, now.Add(limitJitter(pause, pause*2)))
	p.mu.Unlock()
}

// refused handles a dial the server turned away as over its connection
// limit. It reports whether the caller should wait for a slot and retry
// rather than count the provider as failing.
func (p *pool) refused(err error, widenGeneration uint64) bool {
	if isIPLimitErr(err) {
		return false
	}
	t := &p.o.limits
	now := time.Now()
	stated := statedConnLimit(err)
	p.mu.Lock()
	// An explicit ceiling remains authoritative during local socket teardown.
	if stated == 0 && p.teardownLocked(t.teardownTime(now)) {
		p.limit.dialAfter = later(p.limit.dialAfter, now.Add(limitJitter(t.refusalPause, t.refusalPause*2)))
		p.mu.Unlock()
		p.teardownRefusals.Add(1)
		if debuggate.Enabled(context.Background(), p.log) {
			p.log.Debug("usenet: connection refused while the server tears down a closed one; retrying", "outcome", logredact.ErrorKind(err))
		}
		return true
	}
	p.limitRefusals.Add(1)
	l := &p.limit
	live := l.dialPeak
	if stated > 0 {
		c := limitCeiling(stated)
		if p.limit.ceiling == 0 || c < p.limit.ceiling {
			p.limit.ceiling = c
			p.limit.stated = stated
		}
		// A stated limit is authoritative even while other handshakes are
		// in flight. Drop any cap learned from an earlier unknown refusal.
		p.limit.cap = 0
	} else if widenGeneration == l.widenGeneration && (live > 0 || errors.Is(err, ErrConnectionLimit)) {
		// Replies from before a widen do not report on the new level.
		// Within a dial wave the peak cannot drop when a socket closes.
		switch {
		case l.refusedAt == 0 || live > l.refusedAt || l.widenStep == 0:
			// First refusal, or more connections than last time held.
			l.widenStep = t.widen
		case l.probed:
			// The level just widened to was refused again.
			l.widenStep = cappedDouble(l.widenStep, t.widen, t.widenMax)
		}
		// Refusals without a widen in between (a burst of dials hitting
		// the limit together) keep the step.
		l.refusedAt, l.probed = live, false
		l.cap = max(live, 1)
		l.widenAt = now.Add(limitJitter(l.widenStep, t.widenMax))
	}
	p.limit.dialAfter = later(p.limit.dialAfter, now.Add(limitJitter(t.refusalPause, t.refusalPause*2)))
	configured := p.targetLocked()
	p.mu.Unlock()
	if n, changed := p.applySize(); changed {
		p.log.Info("usenet: server allows fewer connections than configured; adapting",
			"configured", configured, "using", n, "server_limit", stated)
	}
	// A capacity response proves the account is full even when every usable
	// socket is still completing its handshake. Scheduling those completions
	// must not turn the same response into a provider/credential failure.
	return live > 0 || errors.Is(err, ErrConnectionLimit) || stated > 0
}

// widenLocked steps an unknown-limit cap up by one after a success, at most
// once per widen interval. It reports whether the cap moved; the caller then
// applies the size outside p.mu. p.mu must be held.
func (p *pool) widenLocked(now time.Time) bool {
	if p.limit.cap == 0 || now.Before(p.limit.widenAt) {
		return false
	}
	if p.limit.widenStep == 0 {
		p.limit.widenStep = p.o.limits.widen
	}
	p.limit.cap++
	p.limit.widenGeneration++
	p.limit.probed = true
	p.limit.widenAt = now.Add(limitJitter(p.limit.widenStep, p.o.limits.widenMax))
	top := p.targetLocked()
	if c := p.limit.ceiling; c > 0 {
		top = min(top, c)
	}
	if p.limit.cap >= top {
		p.limit.cap = 0
	}
	return true
}

// heldLocked notes a command completing while the pool has more established
// connections than the server carried at its last refusal: that level holds,
// so widening returns to its shortest step. p.mu must be held.
func (p *pool) heldLocked() {
	l := &p.limit
	if l.refusedAt > 0 && p.live-l.dialing > l.refusedAt {
		l.widenStep = p.o.limits.widen
	}
}

// paceDial waits until a handshake may start on this pool. The circuit
// breaker's half-open probe skips it (see dialNew): once the breaker has
// tripped, its own backoff gates dials, and stacking both would only stretch
// recovery. The breaker alone misses one case this covers: new dials failing
// while command successes on existing connections keep resetting it.
func (p *pool) paceDial(ctx context.Context) error {
	p.mu.Lock()
	wait := time.Until(p.limit.dialAfter)
	p.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-p.stop:
		return ErrPoolClosed
	}
}

// dialSucceeded records an established socket, clears handshake backoff,
// and raises an unknown-limit cap if more sockets are now open simultaneously.
func (p *pool) dialSucceeded() {
	resized := false
	p.mu.Lock()
	p.limit.dialing--
	p.limit.dialFails = 0
	p.limit.dialAfter = time.Time{}
	est := p.live - p.limit.dialing
	p.limit.dialPeak = max(p.limit.dialPeak, est)
	if p.limit.cap > 0 {
		if est > p.limit.cap {
			top := p.targetLocked()
			if c := p.limit.ceiling; c > 0 {
				top = min(top, c)
			}
			if est >= top {
				p.limit.cap = 0
			} else {
				p.limit.cap = est
			}
			resized = true
		}
	}
	p.mu.Unlock()
	if resized {
		p.applySize()
	}
}

// dialFailed backs off the next handshake exponentially, with jitter.
func (p *pool) dialFailed() {
	t := &p.o.limits
	p.mu.Lock()
	defer p.mu.Unlock()
	p.limit.dialFails++
	d := t.backoffMin
	for i := 1; i < p.limit.dialFails && d < t.backoffMax; i++ {
		d = cappedDouble(d, t.backoffMin, t.backoffMax)
	}
	d += time.Duration(rand.Float64() * float64(d) / 8)
	p.limit.dialAfter = later(p.limit.dialAfter, time.Now().Add(min(d, t.backoffMax)))
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// limitJitter spreads capacity retries across clients sharing an account.
func limitJitter(d, cap time.Duration) time.Duration {
	return min(d+time.Duration(rand.Float64()*float64(d)/8), cap)
}
