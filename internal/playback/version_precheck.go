package playback

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// versionPrechecker is implemented by resolvers that can run a picked
// version's candidate check ahead of Play (resolver.PrecheckVersions).
type versionPrechecker interface {
	PrecheckVersions(ctx context.Context, req core.ResolveRequest, selector string, offer core.Release, limit int) int
}

const (
	// detailVersionPrechecks is how many filled version slots an opened
	// detail page pre-checks.
	detailVersionPrechecks = 2
	// versionPrecheckTimeout bounds one run, including its wait for the
	// release search the detail page started.
	versionPrecheckTimeout = 45 * time.Second
	// versionPrecheckCooldown keeps a reopened page, or a version's item
	// read again, from asking for the same work twice.
	versionPrecheckCooldown = time.Minute
	// maxVersionPrecheckRuns bounds concurrent runs across viewers.
	maxVersionPrecheckRuns = 2
)

type versionPrecheckRun struct {
	userID   int64
	key      core.RatingKey
	selector string
}

type versionPrecheckRuns struct {
	mu      sync.Mutex
	running map[versionPrecheckRun]bool
	last    map[versionPrecheckRun]time.Time
}

var _ core.VersionPrechecker = (*Manager)(nil)

// PrecheckVersion implements core.VersionPrechecker: the viewer is about to
// play the non-Auto version selector of key (offer is the release their menu
// showed for it, when known). Its candidate check runs now in the
// background, so Play reuses it. No warm entry is made: Auto's warm-up and
// every Auto Play are untouched.
func (m *Manager) PrecheckVersion(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, selector string, offer core.Release) bool {
	if m == nil || user == nil || selector == "" || core.IsAutoVersionSelector(selector) {
		return false
	}
	// A client reading items like a library sync gets no speculative work.
	// The detail page already counted this title; a repeat does not count.
	if m.DetailBurst(user.ID, caps.ClientID, key) {
		return false
	}
	return m.scheduleVersionPrechecks(user, key, caps, selector, offer, 1)
}

// scheduleVersionPrechecks starts one bounded background pre-check run for
// key. selector "" covers the filled non-Auto slots of an opened detail page
// (at most limit of them). Callers apply the detail-page gates (detail
// bursts and library syncs); this applies the owner's speculation settings,
// the viewer's own playback and per-title and global bounds.
func (m *Manager) scheduleVersionPrechecks(user *core.User, key core.RatingKey, caps core.ClientCaps, selector string, offer core.Release, limit int) bool {
	if m == nil || user == nil || caps.ClientID == "" || key.IsPluginKey() {
		return false
	}
	if kind := key.Kind(); kind != core.KindMovie && kind != core.KindEpisode {
		return false
	}
	pre, ok := m.deps.Resolver.(versionPrechecker)
	if !ok || m.deps.Catalog == nil {
		return false
	}
	cfg := m.config().Cache
	if cfg.DisableSpeculation || cfg.Mode == "off" || cfg.DetailWarmup == "off" {
		return false
	}
	run := versionPrecheckRun{userID: user.ID, key: key, selector: selector}
	id := identity{userID: user.ID, clientID: caps.ClientID, key: key, surface: m.playbackSurface(string(caps.Protocol))}
	now := m.now()
	r := &m.versionPrechecks
	r.mu.Lock()
	if r.running == nil {
		r.running = map[versionPrecheckRun]bool{}
		r.last = map[versionPrecheckRun]time.Time{}
	}
	for k, at := range r.last {
		if now.Sub(at) >= versionPrecheckCooldown {
			delete(r.last, k)
		}
	}
	if at, ok := r.last[run]; r.running[run] || len(r.running) >= maxVersionPrecheckRuns || (ok && now.Sub(at) < versionPrecheckCooldown) {
		r.mu.Unlock()
		return false
	}
	// The viewer's own starting or running playback comes first, and a
	// Play already starting checks for itself.
	m.mu.Lock()
	stopped := m.closed || m.draining || m.userPlaybackActiveLocked(user.ID)
	var warm *warmEntry
	if selector == "" {
		warm = m.warm[id]
	}
	if !stopped {
		m.wg.Add(1)
	}
	m.mu.Unlock()
	if stopped {
		r.mu.Unlock()
		return false
	}
	r.running[run] = true
	r.last[run] = now
	r.mu.Unlock()

	u := *user
	go func() {
		defer m.wg.Done()
		defer func() {
			r.mu.Lock()
			delete(r.running, run)
			r.mu.Unlock()
		}()
		parent, cancelParent := context.WithCancel(core.WithIndexerPurpose(m.ctx, core.IndexerPurposeWarmup))
		defer cancelParent()
		if warm != nil && warm.detailPreparation && warm.extrasOwner != nil {
			// The warm's cache-only search is invisible to the resolver's
			// live-search watcher. Let it finish before a speculative slot
			// check can request a refill, and yield to foreground Play.
			select {
			case <-warm.done:
			case <-m.ctx.Done():
				return
			}
			m.mu.Lock()
			foreground := m.hasFlightLocked(id) || m.userPlaybackActiveLocked(user.ID)
			failed := warm.res == nil
			m.mu.Unlock()
			if foreground {
				return
			}
			// A miss can still leave the picker eligible for a cache refill.
			// A successful warm's optional work remains revocable by Play.
			if !failed {
				if warm.extrasOwner.Err() != nil {
					return
				}
				stop := context.AfterFunc(warm.extrasOwner, cancelParent)
				defer stop()
			}
		}
		ctx, cancel := context.WithTimeout(parent, versionPrecheckTimeout)
		defer cancel()
		title, err := m.deps.Catalog.Get(ctx, key)
		if err != nil || title == nil || title.Key != key || (title.Type != core.TypeMovie && title.Type != core.TypeEpisode) || title.IsFutureRelease(m.now()) {
			return
		}
		u = m.effectiveResolveUser(ctx, u)
		req := m.versionProbeRequest(ctx, &u, title, caps)
		started := time.Now()
		n := pre.PrecheckVersions(ctx, req, selector, offer, limit)
		trigger := "detail"
		if selector != "" {
			trigger = "version"
		}
		// The checks themselves log their own start, end and reuse; this
		// is the wait for the detail page's search and the slot choice.
		m.log.Info("picked version warm scheduled", "key", key, "trigger", trigger, "checks", n,
			"duration_ms", time.Since(started).Milliseconds(), "outcome", logredact.ErrorKind(ctx.Err()))
	}()
	return true
}
