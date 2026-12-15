package playback

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// damageState belongs to a generation, never to a release globally. Minor
// artifacts keep playing while one alternate is prepared. Burst hysteresis uses
// byte progress rather than wall time so parallel range requests and pauses
// cannot reset the budget. A lifetime budget also bounds intermittent damage.
type damageState struct {
	once                                        sync.Once
	mu                                          sync.Mutex
	preparing                                   bool
	prepared                                    *core.Resolution
	aheadPrepared                               *core.Resolution
	aheadStarted                                bool               // protected by sess.mu
	aheadCancel                                 context.CancelFunc // protected by sess.mu
	burstStart, lastEnd, burstBytes, totalBytes int64
	burstCount, totalCount                      int
	burstConcealed                              bool
}

func (m *Manager) installDamageHandler(g *generation) {
	if !g.sess.isRegistered() {
		return
	}
	g.damage.once.Do(func() {
		if src, ok := g.src.(core.RepairReporter); ok {
			src.SetRepairHandler(func(event core.RepairEvent) core.RepairWindow { return m.noteRepair(g, event) })
		}
		if src, ok := g.src.(core.DamageReporter); ok {
			src.SetDamageHandler(func(offset, length int64) bool { return m.noteDamage(g, offset, length) })
		}
		if src, ok := g.src.(core.ReadAheadGapReporter); ok && !g.sess.isKind() {
			src.SetReadAheadGapHandler(func(offset int64) bool { return m.prepareReadAheadAlternate(g, offset) })
		}
	})
}

func (m *Manager) noteDamage(g *generation, offset, length int64) bool {
	s := g.sess
	if s.isClosed() || s.current() != g {
		return false
	}
	m.prepareDamageAlternate(g)
	// A zero length is an early notification, before payload safety is proved.
	if length <= 0 {
		return false
	}
	d := &g.damage
	d.mu.Lock()
	if d.burstCount == 0 || offset >= d.lastEnd+(32<<20) {
		d.burstStart = offset
		d.burstBytes = 0
		d.burstCount = 0
		d.burstConcealed = false
	}
	d.burstCount++
	d.totalCount++
	d.burstBytes += length
	d.totalBytes += length
	d.lastEnd = max(d.lastEnd, offset+length)
	// At most two isolated gaps per burst, 1 MiB each, <=12.5% of the
	// damaged region (with an 8 MiB startup allowance), 8 MiB per source.
	// Crossing any threshold returns the original source error to the existing
	// direct/remux-aware failover path; this callback never swaps a source.
	window := max(int64(8<<20), d.lastEnd-d.burstStart)
	conceal := length <= 1<<20 && d.burstCount <= 2 && d.burstBytes <= 2<<20 &&
		d.burstBytes <= window/8 && d.totalBytes <= 8<<20 && d.totalCount <= 16
	first := conceal && !d.burstConcealed
	d.burstConcealed = d.burstConcealed || conceal
	d.mu.Unlock()
	if first {
		m.reportConcealedDamage(g, offset, length)
	}
	return conceal
}

// Coalesce parallel sessions on the same release and bound the amount of
// remembered state. Entries are reclaimed on demand only.
type damageReports struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (d *damageReports) allow(release string, now time.Time) bool {
	const cooldown = time.Minute
	const capacity = 1024
	d.mu.Lock()
	defer d.mu.Unlock()
	if last, ok := d.last[release]; ok && now.Sub(last) < cooldown {
		return false
	}
	if len(d.last) >= capacity {
		for id, last := range d.last {
			if now.Sub(last) >= cooldown {
				delete(d.last, id)
			}
		}
		if len(d.last) >= capacity {
			return false
		}
	}
	if d.last == nil {
		d.last = make(map[string]time.Time)
	}
	d.last[release] = now
	return true
}

func (m *Manager) reportConcealedDamage(g *generation, offset, length int64) {
	id := g.releaseID()
	if id == "" {
		id = g.src.ReleaseID()
	}
	now := m.now()
	if !m.damageReports.allow(id, now) {
		return
	}
	release := id
	if g.res != nil && g.res.Release.Name != "" {
		release = g.res.Release.Name
	}
	release = logredact.String(release)
	m.log.Warn("concealed Usenet gap", "release", release, "offset", offset, "length", length)
	m.recordTimeline(g.sess, TimelineEvent{
		At: now, Kind: "damage_concealed", Level: "warn",
		Message: "Usenet data gap concealed",
		Detail:  fmt.Sprintf("%s · %d + %d B", release, offset, length),
	})
}

func (m *Manager) prepareDamageAlternate(g *generation) {
	if g.sess.isKind() {
		return
	}
	d := &g.damage
	d.mu.Lock()
	if d.preparing {
		d.mu.Unlock()
		return
	}
	d.preparing = true // one bounded preparation per generation, including failures
	d.mu.Unlock()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(g.ctx, min(m.opts.FailoverTimeout, 20*time.Second))
		defer cancel()
		s := g.sess
		if s.stopCtx != nil {
			stop := context.AfterFunc(s.stopCtx, cancel)
			defer stop()
		}
		s.mu.Lock()
		tried := append(slices.Clone(s.tried), g.releaseID())
		alternates := slices.Clone(s.alternates)
		direct := s.decision == core.DecisionDirectPlay && !isTransportStream(s.container, s.name)
		s.mu.Unlock()
		if direct {
			alternates = orderExactSizeFirst(alternates, g.res.Release)
		}
		res, err := m.nextResolutionTracking(g.withReadAheadAlternate(ctx), s, &tried, nil, alternates, searchKnownAlternates)
		if err != nil || ctx.Err() != nil {
			return
		}
		// Keep the original source, history, pins, and session count untouched.
		// Failover can consume the NZB while its initial bytes are still warming.
		d.mu.Lock()
		d.prepared = res
		d.mu.Unlock()
		_ = m.deps.Engine.Prefetch(ctx, res.Release.ID, res.NZB, 0, 256<<10)
		// Warm near the viewer too: an opening alone is useless for a hole
		// halfway through a movie. This is only a hint; failover aligns exactly.
		position, _, _ := m.repairHorizon(g, core.RepairEvent{Offset: -1})
		if duration := g.infoSnapshot().Duration; duration > 0 && position > 0 && res.Release.Size > 0 {
			off := int64(float64(res.Release.Size) * float64(max(0, position-6*time.Second)) / float64(duration))
			_ = m.deps.Engine.Prefetch(ctx, res.Release.ID, res.NZB, off, 4<<20)
		}
	}()
}

func (g *generation) takeDamageResolution(tried []string) *core.Resolution {
	g.damage.mu.Lock()
	defer g.damage.mu.Unlock()
	res := g.damage.prepared
	g.damage.prepared = nil
	if res == nil || slices.Contains(tried, res.Release.ID) {
		return nil
	}
	return res
}
