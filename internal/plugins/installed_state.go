package plugins

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
)

const pluginRecordsInvalidation = "invalidate:plugins"

// runtimeRecord identifies the code and connection used to open a runtime.
// packageRevision distinguishes installs that reuse the same version and manifest.
type runtimeRecord struct {
	packageRevision, version, manifest, source, roles string
}

func runtimeRecordFor(r Record) runtimeRecord {
	return runtimeRecord{r.packageRevision, r.Version, string(r.ManifestRaw), r.SourceURL, r.rolesRevision}
}

func sameInstalledRecord(a, b Record) bool {
	return runtimeRecordFor(a) == runtimeRecordFor(b) &&
		a.Enabled == b.Enabled && a.Shadow == b.Shadow && a.Verified == b.Verified &&
		a.SourceKind == b.SourceKind && a.Name == b.Name &&
		slices.Equal(a.RolesOff, b.RolesOff) && a.Manifest.SourceScope() == b.Manifest.SourceScope() &&
		a.ReplaceLibraries == b.ReplaceLibraries
}

type installedRefresh struct {
	all, notify, peer bool
	owners            map[string]bool
}

func (r *installedRefresh) merge(other installedRefresh) {
	r.all = r.all || other.all
	r.notify = r.notify || other.notify
	r.peer = r.peer || other.peer
	for id := range other.owners {
		if r.owners == nil {
			r.owners = make(map[string]bool)
		}
		r.owners[id] = true
	}
}

func refreshInstalled(peer bool, owners []string) installedRefresh {
	r := installedRefresh{peer: peer, notify: true}
	for _, id := range owners {
		if id == "" {
			r.all = true
			continue
		}
		if r.owners == nil {
			r.owners = make(map[string]bool)
		}
		r.owners[id] = true
	}
	return r
}

type installedState struct {
	mu               sync.Mutex
	running, pending bool
	refresh          installedRefresh
	records          map[string]Record // only accessed by the active reconciler
}

// reconcileInstalled serializes the snapshot and its projections. A change
// raised by a sync hook queues another pass, including when a hook disables
// its own plugin. The active caller drains those passes before returning.
func (m *Manager) reconcileInstalled(ctx context.Context, refresh installedRefresh) error {
	state := &m.installed
	state.mu.Lock()
	state.refresh.merge(refresh)
	state.pending = true
	if state.running {
		state.mu.Unlock()
		return nil
	}
	state.running = true
	for {
		refresh = state.refresh
		state.refresh = installedRefresh{}
		state.pending = false
		state.mu.Unlock()

		err := m.applyInstalledSnapshot(ctx, refresh)

		state.mu.Lock()
		if err != nil {
			state.refresh.merge(refresh)
		}
		if err != nil || !state.pending {
			state.running = false
			state.mu.Unlock()
			return err
		}
	}
}

func (m *Manager) applyInstalledSnapshot(ctx context.Context, refresh installedRefresh) error {
	recs, err := m.store.list(ctx)
	if err != nil {
		return err
	}
	previous := m.installed.records
	next := make(map[string]Record, len(recs))
	for _, r := range recs {
		next[r.ID] = r
	}
	for id := range previous {
		if _, ok := next[id]; !ok {
			m.removeInstalledOwner(ctx, id)
		}
	}

	// A runtime can be opened before Start or before its first invalidation.
	m.mu.Lock()
	missing := make(map[string]struct{})
	for key := range m.runtimes {
		id := strings.TrimSuffix(key, addonRuntimeSuffix)
		if _, applied := previous[id]; applied {
			continue
		}
		if _, exists := next[id]; !exists {
			missing[id] = struct{}{}
		}
	}
	m.mu.Unlock()
	if !refresh.peer {
		for id := range refresh.owners {
			if _, applied := previous[id]; !applied {
				if _, exists := next[id]; !exists {
					missing[id] = struct{}{}
				}
			}
		}
	}
	for id := range missing {
		m.removeInstalledOwner(ctx, id)
	}
	for _, r := range recs {
		old, known := previous[r.ID]
		force := refresh.all || refresh.owners[r.ID]
		recovered := false
		if refresh.peer {
			// Retry even damaged settings after an explicit peer change, but
			// leave a busy owner's notification delivery free to finish.
			_, recovered = m.retryPluginSettingsWithLock(ctx, r.ID, false, true)
		}
		if !known || !sameInstalledRecord(old, r) || force || recovered {
			var replacement *Record
			if refresh.peer && known && CompareSemVer(r.Version, old.Version) > 0 {
				replacement = &r
			}
			m.applyInstalledOwner(ctx, r, !known || runtimeRecordFor(old) != runtimeRecordFor(r) || force && refresh.peer, replacement)
		}
	}
	m.mu.Lock()
	m.posterBadgesLoaded = true
	m.liveFeedsLoaded = true
	m.mu.Unlock()
	m.installed.records = next
	if refresh.notify && m.deps.OnRecordsChanged != nil {
		m.deps.OnRecordsChanged()
	}
	return nil
}

func (m *Manager) applyInstalledOwner(ctx context.Context, r Record, restart bool, replacement *Record) {
	m.mu.Lock()
	current := runtimeRecordFor(r)
	stale := false
	for _, key := range [2]string{r.ID, r.ID + addonRuntimeSuffix} {
		if opened, ok := m.runtimeRecords[key]; ok && opened != current {
			stale = true
		}
	}
	var runtimes [2]Runtime
	close := stale || !r.Enabled || restart
	if close {
		runtimes = m.detachRuntimesLocked(r.ID)
	}
	m.mu.Unlock()
	if close {
		retry := m.stopActionJobs(r.ID, replacement)
		m.closeDetachedRuntimes(r.ID, runtimes)
		defer m.requeueScheduledJobs(retry)
	} else if r.Shadow {
		m.closeHostedTCPScopes(r.ID)
	}
	m.syncDescriptors(ctx, r)
}

func (m *Manager) broadcast(ctx context.Context, refresh ...string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	m.store.invalidateSettings()
	m.store.invalidateHostAccess()
	if err := m.reconcileInstalled(ctx, refreshInstalled(false, refresh)); err != nil {
		m.log.Warn("plugins: refresh installed plugins", "err", err)
	}
	if m.deps.Bus != nil {
		msg := strings.Join(append([]string{m.busOrigin}, refresh...), "\n")
		_ = m.deps.Bus.Publish(ctx, pluginRecordsInvalidation, []byte(msg))
	}
}

// SubscribeInvalidations applies the same installed snapshot on a normal
// delivery and after reconnect, when any number of changes may have been missed.
func (m *Manager) SubscribeInvalidations() func() {
	if m.deps.Bus == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	var retryMu sync.Mutex
	var retrying bool
	var failures uint64
	var retryWG sync.WaitGroup
	reconcile := func(refresh installedRefresh) error {
		pass, done := context.WithTimeout(ctx, 30*time.Second)
		defer done()
		return m.reconcileInstalled(pass, refresh)
	}
	refresh := func(owners []string) {
		if ctx.Err() != nil {
			return
		}
		m.store.invalidateSettings()
		m.store.invalidateHostAccess()
		m.forgetAllSeasons()
		err := reconcile(refreshInstalled(true, owners))
		if err == nil {
			return
		}
		retryMu.Lock()
		defer retryMu.Unlock()
		failures++
		if retrying || ctx.Err() != nil {
			return
		}
		m.log.Warn("plugins: refresh peer plugin records", "err", err)
		retrying = true
		retryWG.Go(func() {
			for delay := time.Second; ; delay = min(2*delay, 30*time.Second) {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				retryMu.Lock()
				seen := failures
				retryMu.Unlock()
				err := reconcile(installedRefresh{})
				retryMu.Lock()
				if err == nil && failures == seen {
					retrying = false
					retryMu.Unlock()
					return
				}
				retryMu.Unlock()
			}
		})
	}
	unsubscribeHostAccess := m.deps.Bus.Subscribe(pluginHostAccessInvalidation, func(origin []byte) {
		if string(origin) != m.busOrigin {
			m.store.invalidateHostAccess()
		}
	})
	unsubscribeSettings := m.deps.Bus.Subscribe(pluginSettingsInvalidation, func(origin []byte) {
		if string(origin) != m.busOrigin {
			m.store.invalidateSettings()
			m.store.invalidateHostAccess()
			m.forgetAllSeasons()
			m.closeHostedPlaybackTCPScopes()
		}
	})
	unsubscribeSettingsStore := m.deps.Bus.Subscribe(pluginSettingsStoreInvalidation, func([]byte) {
		m.store.invalidateSettings()
	})
	// A resync means any number of invalidations may have been missed, so it
	// must do everything a settings invalidation does, not just refresh:
	// hosted playback scopes opened under the old settings close too.
	unsubscribeResync := m.deps.Bus.Subscribe(clusterbus.TopicResync, func([]byte) {
		m.closeHostedPlaybackTCPScopes()
		refresh(nil)
	})
	unsubscribePlugins := m.deps.Bus.Subscribe(pluginRecordsInvalidation, func(payload []byte) {
		origin, owners, targeted := strings.Cut(string(payload), "\n")
		if m.busOrigin != "" && origin == m.busOrigin {
			return
		}
		if targeted {
			refresh(strings.Split(owners, "\n"))
		} else {
			refresh(nil)
		}
	})
	return func() {
		retryMu.Lock()
		cancel()
		retryMu.Unlock()
		unsubscribeHostAccess()
		unsubscribePlugins()
		unsubscribeSettings()
		unsubscribeSettingsStore()
		unsubscribeResync()
		retryWG.Wait()
	}
}

// removeInstalledOwner handles node-local projections. Durable data cleanup is
// run by the uninstalling node, so replay cannot delete a later installation.
func (m *Manager) removeInstalledOwner(ctx context.Context, id string) {
	m.closeRuntime(id)
	m.syncDescriptors(ctx, Record{ID: id, Removed: true})
	m.jobs.Range(func(key, value any) bool {
		if strings.HasPrefix(key.(string), id+"|") {
			m.jobs.Delete(key)
		}
		return true
	})
	m.fetchTrafficMu.Lock()
	for key := range m.fetchTraffic {
		if key.plugin == id {
			delete(m.fetchTraffic, key)
		}
	}
	m.fetchTrafficMu.Unlock()
	m.settingsQuarantine.Delete(id)
	m.globalSearch.Delete(id)
	m.clearBlockedLocalHosts(id)
	m.clearBlockedOperatorHosts(id)
	m.clearAISearchCache(id)
	m.mu.Lock()
	delete(m.liveFeeds, id)
	delete(m.shadow, id)
	delete(m.tcpBudgets, id)
	delete(m.eventPublishTimes, id)
	delete(m.usenetCheckTimes, id)
	delete(m.aiCompleteTimes, id)
	delete(m.mediaProbeTimes, id)
	delete(m.folderFrameTimes, id)
	for key := range m.aiSearchTimes {
		if strings.HasPrefix(key, id+"\x00") {
			delete(m.aiSearchTimes, key)
		}
	}
	for key := range m.nextRun {
		if strings.HasPrefix(key, id+"|") {
			delete(m.nextRun, key)
		}
	}
	for key := range m.scheduleInFlight {
		if strings.HasPrefix(key, id+"|") {
			delete(m.scheduleInFlight, key)
		}
	}
	for key := range m.scheduleJobs {
		if strings.HasPrefix(key, id+"|") {
			delete(m.scheduleJobs, key)
		}
	}
	hooks := append([]func(context.Context, string){}, m.removeHooks...)
	m.mu.Unlock()
	for _, fn := range hooks {
		fn(ctx, id)
	}
}

// runtimeAtRecord validates a cache miss against the current stored record.
// A stale caller cannot evict a newer runtime after another reconcile.
func (m *Manager) runtimeAtRecord(ctx context.Context, r Record, key string) (Runtime, uint64, error) {
	want := runtimeRecordFor(r)
	m.mu.Lock()
	if m.runtimeReplacing[r.ID] {
		m.mu.Unlock()
		return nil, 0, ErrUnavailable
	}
	epoch := m.runtimeEpoch[r.ID]
	rt := m.runtimes[key]
	opened, tracked := m.runtimeRecords[key]
	m.mu.Unlock()
	samePackage := opened == want
	if want.packageRevision != "" {
		// Manifest-only edits can change the routes and permissions exposed
		// by the record. A package replacement changes the code underneath.
		samePackage = opened.packageRevision == want.packageRevision
	}
	if rt != nil && (!tracked || samePackage) {
		return rt, epoch, nil
	}
	if len(r.ManifestRaw) != 0 {
		current, err := m.store.cachedRecord(ctx, r.ID)
		if err != nil {
			return nil, 0, err
		}
		if !current.Enabled || runtimeRecordFor(current) != want {
			return nil, 0, ErrUnavailable
		}
	}
	if rt != nil {
		if !m.closeRuntimeAtEpoch(r.ID, epoch) {
			return nil, 0, ErrUnavailable
		}
		epoch++
	}
	return nil, epoch, nil
}
