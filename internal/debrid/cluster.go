package debrid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// Debrid accounts in a cluster.
//
// Several nodes share one debrid account, so account-wide behaviour is
// coordinated through the shared database and the cluster bus:
//
//   - Concurrency: each provider allows providerParallel API calls at once
//     per account; a clustered node uses its weighted share (SetConcurrencyShare,
//     recomputed by internal/app on membership changes).
//   - Back-off: a pause one node observes (rate limit, rejected key,
//     repeated failures) is broadcast on "debrid:backoff" and applied by
//     every node; a success after the pause broadcasts its end.
//   - Adding torrents: before adding a magnet a node claims (provider, hash)
//     in debrid_torrents; the others wait for the winner's torrent id, so
//     the account never holds the same torrent twice.
//   - Removal: a node streaming a torrent holds a lease in debrid_leases;
//     a torrent is removed from the account only when nobody holds one.
//   - Known-cached answers: a node that learns whether a hash is cached
//     publishes "invalidate:debrid" with the providerID|hash keys, and the
//     other nodes re-read those rows.
//
// A standalone server never calls SetCluster and keeps every one of these
// in-process, exactly as before.

func init() {
	store.Register("debrid", 2, `
ALTER TABLE debrid_torrents ADD COLUMN claimed_by TEXT NOT NULL DEFAULT '';
ALTER TABLE debrid_torrents ADD COLUMN claimed_at INTEGER NOT NULL DEFAULT 0;
CREATE TABLE debrid_leases (
  provider_id TEXT NOT NULL,
  torrent_id  TEXT NOT NULL,
  node_id     TEXT NOT NULL,
  expires_at  INTEGER NOT NULL,
  PRIMARY KEY (provider_id, torrent_id, node_id)
);
CREATE INDEX debrid_leases_node ON debrid_leases(node_id);`)
}

// TopicBackoff carries provider pauses between nodes.
const TopicBackoff = "debrid:backoff"

// TopicAnalysisPause carries background-analysis pauses between nodes. It
// is separate from TopicBackoff: a rate-limited CDN read stops analysis
// everywhere without pausing the provider's API.
const TopicAnalysisPause = "debrid:analysis-pause"

var (
	// claimStale is when another node may take over an add claim whose
	// holder never finished (crashed mid-add).
	claimStale = 2 * time.Minute
	// claimWait bounds how long a node waits for another node's add.
	claimWait = 60 * time.Second
	// claimPoll is how often a waiting node re-reads the claim.
	claimPoll = 250 * time.Millisecond
	// leaseRefresh and leaseTTL keep a streaming node's leases alive; a
	// crashed node's leases lapse after leaseTTL.
	leaseRefresh = 30 * time.Second
	leaseTTL     = 90 * time.Second
)

// SetCluster connects the cluster bus (nil disconnects). A standalone
// server never calls it.
func (s *Service) SetCluster(node clusterbus.Node) {
	s.clusterMu.Lock()
	old, unsubs := s.inval, s.unsubs
	s.inval, s.unsubs, s.node = nil, nil, node
	if node != nil {
		s.origin = clusterbus.NewOrigin()
		s.inval = clusterbus.NewInvalidator(node, "debrid", s.log, s.applyKnown)
		s.unsubs = []func(){
			node.Subscribe(TopicBackoff, s.onBackoff),
			node.Subscribe(TopicAnalysisPause, s.onAnalysisPause),
		}
	}
	s.clusterMu.Unlock()
	if node != nil && s.opts.InstallID == "" {
		// Without an installation id the stale sweep keys on the node.
		s.claims.markStale("", node.NodeID(), s.claimsStart)
	}
	if node != nil && s.opts.KeepRemovalNotifyTx == nil {
		s.startClaimCleanup(node.NodeID())
	}
	old.Close()
	for _, u := range unsubs {
		u()
	}
}

// clusterNode is the cluster surface, nil standalone.
func (s *Service) clusterNode() clusterbus.Node {
	s.clusterMu.RLock()
	defer s.clusterMu.RUnlock()
	return s.node
}

// ---------------------------------------------------------------------------
// Concurrency share.

// SetConcurrencyShare divides each provider's account-wide API concurrency
// among cluster nodes: share receives the account limit and returns this
// node's part, clamped to 1..limit. Nil restores the account limit. Calls
// in flight finish; the new limit applies to new calls.
func (s *Service) SetConcurrencyShare(share func(configured int) int) {
	s.clusterMu.Lock()
	s.share = share
	s.clusterMu.Unlock()
	s.mu.RLock()
	entries := append([]*entry(nil), s.entries...)
	s.mu.RUnlock()
	n := s.slotsFor(providerParallel)
	for _, e := range entries {
		e.sem.resize(n)
	}
}

// slotsFor is this node's share of an account-wide limit.
func (s *Service) slotsFor(configured int) int {
	s.clusterMu.RLock()
	share := s.share
	s.clusterMu.RUnlock()
	if share == nil {
		return configured
	}
	return min(max(share(configured), 1), configured)
}

// limiter is a counting semaphore whose size can change while in use.
type limiter struct {
	mu          sync.Mutex
	limit       int
	used        int
	waiting     int
	wake        chan struct{} // closed and replaced whenever a slot may be free
	onSaturated func(active, maxConns, waiting int)
}

func newLimiter(n int) *limiter { return &limiter{limit: max(n, 1), wake: make(chan struct{})} }

func (l *limiter) acquire(ctx context.Context) error {
	for {
		l.mu.Lock()
		if l.used < l.limit {
			l.used++
			l.mu.Unlock()
			return nil
		}
		l.waiting++
		w := l.wake
		onSat := l.onSaturated
		active, maxConns, waiting := l.used, l.limit, l.waiting
		l.mu.Unlock()
		if onSat != nil {
			onSat(active, maxConns, waiting)
		}
		select {
		case <-w:
			l.mu.Lock()
			l.waiting--
			l.mu.Unlock()
		case <-ctx.Done():
			l.mu.Lock()
			l.waiting--
			l.mu.Unlock()
			return ctx.Err()
		}
	}
}

func (l *limiter) tryAcquire(reserved int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.used >= l.limit-reserved || l.waiting != 0 {
		return false
	}
	l.used++
	return true
}

// reacquire is acquire for a caller that must end up holding a slot (its
// release is deferred): when ctx ends first the slot is taken anyway, over
// the limit, and ctx's error returned.
func (l *limiter) reacquire(ctx context.Context) error {
	err := l.acquire(ctx)
	if err != nil {
		l.mu.Lock()
		l.used++
		l.mu.Unlock()
	}
	return err
}

func (l *limiter) release() {
	l.mu.Lock()
	l.used--
	l.signalLocked()
	l.mu.Unlock()
}

func (l *limiter) resize(n int) {
	l.mu.Lock()
	l.limit = max(n, 1)
	l.signalLocked()
	l.mu.Unlock()
}

func (l *limiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}

func (l *limiter) signalLocked() {
	close(l.wake)
	l.wake = make(chan struct{})
}

// ---------------------------------------------------------------------------
// Back-off broadcast.

// backoffEvent is a provider pause (State "backoff", "auth_failed", "rate_limited", Until
// in Unix milliseconds) or, with State empty, the end of one.
type backoffEvent struct {
	Provider string `json:"provider"`
	State    string `json:"state,omitempty"`
	Until    int64  `json:"until,omitempty"`
	Error    string `json:"error,omitempty"`
}

// shortError trims a provider error for the bus and status pages.
func shortError(msg string) string {
	const limit = 200
	if len(msg) <= limit {
		return msg
	}
	return textclip.Bytes(msg, limit) + "…"
}

// observe updates e's breaker after a call and broadcasts a pause or its
// end to the other nodes.
func (s *Service) observe(e *entry, err error) {
	if e.api != nil && errors.Is(err, ErrRateLimited) && core.SourceRetryAt(err).IsZero() && e.api.cooldown() == nil {
		var limited *rateLimitError
		delay := time.Duration(0)
		if errors.As(err, &limited) {
			delay = limited.retryAfter
		}
		e.api.pauseRefusal(delay)
	}
	ev, prevState, outageDur := e.observeTransition(s.now(), err)
	if ev == nil {
		return
	}
	s.emitBreakerEvent(e, prevState, ev, outageDur)
	s.notifyChange()
	s.publishBackoff(*ev)
}

func (s *Service) pacedAccount(p *accountPacer) *entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range s.entries {
		if e.api == p {
			return e
		}
	}
	return nil
}

func (s *Service) publishAccountPause(p *accountPacer, until time.Time, started bool) {
	s.notifyChange()
	account := s.pacedAccount(p)
	if account == nil {
		return
	}
	cfg := account.config()
	if started {
		s.log.Warn("account asked Ether to slow down", "provider", displayName(cfg), "provider_id", cfg.ID, "retry_at", until)
		s.emitRateLimited(cfg, until)
	}
	s.publishBackoff(backoffEvent{Provider: cfg.ID, State: "rate_limited", Until: until.UnixMilli()})
}

func (s *Service) publishBackoff(ev backoffEvent) {
	node := s.clusterNode()
	if node == nil {
		return
	}
	s.clusterMu.RLock()
	origin := s.origin
	s.clusterMu.RUnlock()
	raw, _ := json.Marshal(ev)
	ctx, cancel := context.WithTimeout(context.Background(), clusterbus.PublishTimeout)
	defer cancel()
	if err := node.Publish(ctx, TopicBackoff, clusterbus.Tag(origin, raw)); err != nil {
		s.log.Warn("debrid: publish provider back-off", "provider", ev.Provider, "err", err)
	}
}

func (s *Service) onBackoff(msg []byte) {
	origin, raw := clusterbus.Untag(msg)
	s.clusterMu.RLock()
	own := origin == s.origin
	s.clusterMu.RUnlock()
	if own {
		return
	}
	var ev backoffEvent
	if json.Unmarshal(raw, &ev) != nil || ev.Provider == "" {
		return
	}
	s.mu.RLock()
	var e *entry
	for _, x := range s.entries {
		if x.config().ID == ev.Provider {
			e = x
		}
	}
	s.mu.RUnlock()
	if e == nil {
		return
	}
	if ev.State == "rate_limited" {
		if e.api != nil {
			e.api.applyPause(time.UnixMilli(ev.Until))
		}
	} else {
		e.applyRemote(s.now(), ev)
	}
	s.notifyChange()
}

// analysisPauseEvent is a background-analysis pause on one account, Until
// in Unix milliseconds.
type analysisPauseEvent struct {
	Provider string `json:"provider"`
	Until    int64  `json:"until"`
}

// publishAnalysisPause tells the other nodes to pause analysis on id.
func (s *Service) publishAnalysisPause(id string, until time.Time) {
	node := s.clusterNode()
	if node == nil {
		return
	}
	s.clusterMu.RLock()
	origin := s.origin
	s.clusterMu.RUnlock()
	raw, _ := json.Marshal(analysisPauseEvent{Provider: id, Until: until.UnixMilli()})
	ctx, cancel := context.WithTimeout(context.Background(), clusterbus.PublishTimeout)
	defer cancel()
	if err := node.Publish(ctx, TopicAnalysisPause, clusterbus.Tag(origin, raw)); err != nil {
		s.log.Warn("debrid: publish analysis pause", "provider", id, "err", err)
	}
}

func (s *Service) onAnalysisPause(msg []byte) {
	origin, raw := clusterbus.Untag(msg)
	s.clusterMu.RLock()
	own := origin == s.origin
	s.clusterMu.RUnlock()
	if own {
		return
	}
	var ev analysisPauseEvent
	if json.Unmarshal(raw, &ev) != nil || ev.Provider == "" {
		return
	}
	s.applyRemoteAnalysisPause(ev.Provider, time.UnixMilli(ev.Until))
}

// applyRemote applies another node's pause, never beyond the longest pause
// this node would set itself and never shortening a longer local one; an
// end-of-pause event lifts the pause.
func (e *entry) applyRemote(now time.Time, ev backoffEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch ev.State {
	case "":
		if e.state != "" || now.Before(e.until) {
			e.failures, e.state, e.until = 0, "", time.Time{}
		}
	case "backoff", "auth_failed":
		limit := maxBackoff
		if ev.State == "auth_failed" {
			limit = authBackoff
		}
		until := time.UnixMilli(ev.Until)
		if until.After(now.Add(limit)) {
			until = now.Add(limit)
		}
		if !until.After(now) || !until.After(e.until) {
			return
		}
		e.state, e.until = ev.State, until
		if ev.Error != "" {
			e.lastError = "another node: " + ev.Error
		}
	}
}

// ---------------------------------------------------------------------------
// Known-cached invalidation.

func knownKey(providerID, hash string) string { return providerID + "|" + hash }

// notifyKnown tells the other nodes these known-map keys changed.
func (s *Service) notifyKnown(keys ...string) {
	if len(keys) == 0 {
		return
	}
	s.clusterMu.RLock()
	iv := s.inval
	s.clusterMu.RUnlock()
	iv.Notify(strings.Join(keys, ","))
}

// applyKnown re-reads the keys another node changed (all: forget every
// remembered answer; knownFor reads the database again).
func (s *Service) applyKnown(ctx context.Context, hints []string, all bool) {
	if all {
		s.knownMu.Lock()
		s.known = map[string]knownState{}
		s.knownMu.Unlock()
		return
	}
	for _, h := range hints {
		for _, key := range strings.Split(h, ",") {
			provider, hash, ok := strings.Cut(key, "|")
			if ok && provider != "" && hash != "" {
				s.reloadKnown(ctx, provider, hash)
			}
		}
	}
}

func (s *Service) reloadKnown(ctx context.Context, providerID, hash string) {
	key := knownKey(providerID, hash)
	var cached int
	var at int64
	err := sql.ErrNoRows
	if s.db != nil {
		err = s.db.QueryRowContext(ctx, `SELECT cached, checked_at FROM debrid_torrents WHERE provider_id = ? AND info_hash = ?`,
			providerID, hash).Scan(&cached, &at)
	}
	s.knownMu.Lock()
	defer s.knownMu.Unlock()
	if err != nil || at <= 0 {
		delete(s.known, key)
		return
	}
	ttl := s.opts.UncachedTTL
	if cached == 1 {
		ttl = s.opts.CachedTTL
	}
	until := time.Unix(at, 0).Add(ttl)
	if !s.now().Before(until) {
		delete(s.known, key)
		return
	}
	s.known[key] = knownState{cached: cached == 1, checkUncertain: cached == 2, until: until}
}

// ---------------------------------------------------------------------------
// Add claims.

// errClaimBusy is returned when another node's add did not finish within
// claimWait (a transient failure: the release is tried again later).
var errClaimBusy = errors.New("debrid: another node is still adding this torrent")

// A dispatched Keep add is unresolved. Let playback try another route.
var errKeepUnconfirmed = fmt.Errorf("%w: %w", errClaimBusy, core.ErrSourceUnavailable)

// errNotCachedElsewhere is another node's add finding the torrent uncached.
var errNotCachedElsewhere = fmt.Errorf("torrent is not cached (checked by another node): %w", core.ErrNotCached)

// claimAdd claims adding (provider, hash) to the account; the caller holds
// one of e's slots (released while waiting). It returns the
// torrent id another node added meanwhile (use it; nothing to add), or ""
// with release (call it when done) when this node won the claim. Without a
// cluster it returns at once. A claim database failure leaves playback
// free to proceed unclaimed. Keep still needs a claim.
func (s *Service) claimAdd(ctx context.Context, e *entry, hash string) (string, func(), error) {
	noop := func() {}
	node := s.clusterNode()
	if node == nil || s.db == nil {
		return "", noop, nil
	}
	token := node.NodeID() + "/" + clusterbus.NewOrigin()
	if core.KeepWork(ctx) {
		token = "keep/" + token
	}
	deadline := s.now().Add(claimWait)
	for {
		tid, won, recentUncached, err := s.tryClaim(ctx, e.config().ID, hash, token)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return "", noop, ctx.Err()
			}
			if core.KeepWork(ctx) || errors.Is(err, errKeepUnconfirmed) {
				return "", noop, err
			}
			s.log.Warn("debrid: claim torrent add", "provider", displayName(e.config()), "err", err)
			return "", noop, nil
		case won:
			g := clusterGuard(ctx)
			return tid, func() { s.releaseClaim(e.config().ID, hash, token, g != nil && g.settled) }, nil
		case tid != "":
			return tid, noop, nil
		case recentUncached:
			// Another node's add just found the torrent uncached.
			return "", noop, fmt.Errorf("debrid: %s: %w", displayName(e.config()), errNotCachedElsewhere)
		}
		// Keep parks at the first contested claim. Its caller still owns
		// the original slot and releases it on return.
		if core.KeepWork(ctx) {
			return "", noop, fmt.Errorf("%w: %w", errClaimBusy, core.ErrBudgetExhausted)
		}
		if !s.now().Before(deadline) {
			return "", noop, errClaimBusy
		}
		// Wait without holding one of this node's provider slots: with a
		// small share, a waiting add must not stall every other call.
		e.release()
		err = sleep(ctx, claimPoll)
		if aerr := e.sem.reacquire(ctx); err == nil {
			err = aerr
		}
		if err != nil {
			return "", noop, err
		}
	}
}

// reclaimAdd claims re-adding a torrent whose remembered id stale turned
// out gone: the stale id is forgotten (unless another node already
// replaced it) and the add is claimed as in claimAdd.
func (s *Service) reclaimAdd(ctx context.Context, e *entry, hash, stale string) (string, func(), error) {
	if s.clusterNode() == nil || s.db == nil {
		return "", func() {}, nil
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE debrid_torrents SET torrent_id = '' WHERE provider_id = ? AND info_hash = ? AND torrent_id = ?`,
		e.config().ID, hash, stale); err != nil {
		s.log.Debug("debrid: forget stale torrent", "err", err)
	}
	if g := clusterGuard(ctx); g.reconciling() || g != nil && g.handedBack {
		// This request already owns reconciliation, or the claim it took
		// over to reconcile was handed back to it. Recheck the hash under
		// the same claim after discarding the stale ID.
		return "", func() {}, nil
	}
	id, release, err := s.claimAdd(ctx, e, hash)
	if id == stale {
		id = "" // nobody re-added it after all
	}
	return id, release, err
}

// reclaimOrFind is reclaimAdd that, on Real-Debrid, then looks on the
// account again for another row of the hash than the stale torrent, which
// failed with cause: one found is used instead of adding. A lookup that
// cannot tell, or lists that still name only the stale torrent, mean no
// add on that account.
func (s *Service) reclaimOrFind(ctx context.Context, e *entry, hash, stale string, cause error) (string, func(), error) {
	id, release, err := s.reclaimAdd(ctx, e, hash, stale)
	finder, ok := e.p.(interface {
		findOther(ctx context.Context, hash, stale string, cause error) (string, error)
	})
	if err != nil || id != "" || !ok {
		return id, release, err
	}
	if id, err = finder.findOther(ctx, hash, stale, cause); err != nil {
		release()
		return "", func() {}, err
	}
	return id, release, nil
}

// tryClaim preserves recorded IDs and recent negative answers. Playback
// can replace a Keep owner without waiting for its lease to expire.
func (s *Service) tryClaim(ctx context.Context, providerID, hash, token string) (tid string, won, recentUncached bool, err error) {
	now := s.now()
	// checked_at 0 on a new row: a claim is not an availability answer.
	// Keep the original dispatch time across takeovers. A crashed
	// reconciler cannot restart the window or discard a recent send.
	const pending = `(debrid_torrents.claimed_by LIKE 'sent/keep/%' OR debrid_torrents.claimed_by LIKE 'reconcile/%')
 AND debrid_torrents.claimed_at >= ?`
	cutoff := now.Add(-keepSendWindow).Unix()
	g := clusterGuard(ctx)
	provision := g != nil && g.provision
	var holder string
	err = s.db.QueryRowContext(ctx, `INSERT INTO debrid_torrents (provider_id, info_hash, torrent_id, cached, checked_at, claimed_by, claimed_at)
VALUES (?, ?, '', 0, 0, ?, ?)
ON CONFLICT (provider_id, info_hash) DO UPDATE SET claimed_by = CASE
 WHEN `+pending+` THEN 'reconcile/' || excluded.claimed_by ELSE excluded.claimed_by END,
 claimed_at = CASE WHEN `+pending+` THEN debrid_torrents.claimed_at ELSE excluded.claimed_at END
WHERE (debrid_torrents.torrent_id = '' OR ?=1 OR (`+pending+`)) AND (debrid_torrents.claimed_by = '' OR debrid_torrents.claimed_at < ?
  OR debrid_torrents.claimed_by LIKE 'sent/keep/%'
  OR ((debrid_torrents.claimed_by LIKE 'keep/%' OR debrid_torrents.claimed_by LIKE 'reconcile/keep/%') AND excluded.claimed_by NOT LIKE 'keep/%'))
  AND NOT (debrid_torrents.torrent_id='' AND debrid_torrents.cached = 0 AND debrid_torrents.checked_at > ?)
RETURNING claimed_by, torrent_id`,
		providerID, hash, token, now.Unix(), cutoff, cutoff, boolInt(provision), cutoff, now.Add(-claimStale).Unix(), now.Add(-s.opts.UncachedTTL).Unix()).Scan(&holder, &tid)
	if err == nil {
		if g != nil {
			g.fresh = holder == token
			if !g.fresh || core.KeepWork(ctx) {
				g.token, g.now = holder, s.now
			}
		} else if holder != token {
			s.releaseClaim(providerID, hash, token, false)
			return "", false, false, errKeepUnconfirmed
		}
		return tid, true, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, false, err
	}
	var cached int
	var at, claimed int64
	err = s.db.QueryRowContext(ctx, `SELECT torrent_id, cached, checked_at, claimed_by, claimed_at FROM debrid_torrents WHERE provider_id = ? AND info_hash = ?`,
		providerID, hash).Scan(&tid, &cached, &at, &holder, &claimed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil // deleted meanwhile: claim again
	}
	if err != nil {
		return "", false, false, err
	}
	if tid == "" && cached == 0 && at > 0 && now.Sub(time.Unix(at, 0)) < s.opts.UncachedTTL {
		return "", false, true, nil
	}
	if claimed >= cutoff && strings.HasPrefix(holder, "reconcile/") {
		return "", false, false, errKeepUnconfirmed
	}
	if provision {
		// An existing ID does not settle an active stream or transfer claim.
		return "", false, false, nil
	}
	return tid, false, false, nil
}

// A pending download may have an ID and an unresolved dispatch at the
// same time. Releasing ownership never restarts the dispatch window.
func (s *Service) releaseClaim(providerID, hash, token string, settled bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, `UPDATE debrid_torrents SET claimed_by = CASE
 WHEN ?=0 AND claimed_by<>? THEN 'sent/keep/pending' ELSE '' END,
 claimed_at = CASE WHEN ?=0 AND claimed_by<>? THEN claimed_at ELSE 0 END
WHERE provider_id = ? AND info_hash = ? AND claimed_by IN (?,?,?)`,
		boolInt(settled), token, boolInt(settled), token, providerID, hash, token, "sent/"+token, "reconcile/"+token); err != nil {
		s.log.Debug("debrid: release torrent add claim", "err", err)
	}
}

// ---------------------------------------------------------------------------
// Streaming leases.

// mayRemove is the AcquireRequest.MayRemove check for a provider: false
// while any node holds an unexpired lease on the torrent (or the leases
// cannot be read). Nil standalone.
func (s *Service) mayRemove(providerID string) func(context.Context, string) bool {
	if s.clusterNode() == nil || s.db == nil {
		return nil
	}
	return func(ctx context.Context, torrentID string) bool {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM debrid_leases WHERE provider_id = ? AND torrent_id = ? AND expires_at > ?`,
			providerID, torrentID, s.now().Unix()).Scan(&n)
		if err != nil {
			s.log.Warn("debrid: torrent kept on the account (streaming leases unreadable)", "provider", providerID, "err", err)
			return false
		}
		if n > 0 {
			s.log.Info("debrid: torrent kept on the account: a node is streaming from it", "provider", providerID, "torrent", torrentID)
		}
		return n == 0
	}
}

type leaseKey struct{ provider, torrent string }

// kickLeases asks the lease worker to bring this node's leases in line with
// its open files (clustered only; the worker starts on first use).
func (e *Engine) kickLeases() {
	node := e.svc.clusterNode()
	if node == nil || e.svc.db == nil {
		return
	}
	e.leaseOnce.Do(func() {
		e.leaseKick = make(chan struct{}, 1)
		e.leaseDone = make(chan struct{})
		go e.runLeases(node.NodeID())
	})
	select {
	case e.leaseKick <- struct{}{}:
	default:
	}
}

// RefreshLeases renews this node's streaming leases now (clustered only),
// e.g. as soon as the database is reachable again after an outage longer
// than the lease lifetime, so no node removes a torrent this node still
// streams from.
func (e *Engine) RefreshLeases() { e.kickLeases() }

func (e *Engine) runLeases(self string) {
	defer close(e.leaseDone)
	t := time.NewTicker(leaseRefresh)
	defer t.Stop()
	for {
		select {
		case <-e.ctx.Done():
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if _, err := e.svc.db.ExecContext(ctx, `DELETE FROM debrid_leases WHERE node_id = ?`, self); err != nil {
				e.log.Debug("debrid: delete streaming leases", "err", err)
			}
			cancel()
			return
		case <-e.leaseKick:
		case <-t.C:
		}
		e.syncLeases(self)
	}
}

// openTorrents is the set of torrents this node's open files stream from.
func (e *Engine) openTorrents() map[leaseKey]bool {
	e.mu.Lock()
	files := make([]*remoteFile, 0, len(e.files))
	for _, f := range e.files {
		if f.refs > 0 {
			files = append(files, f)
		}
	}
	e.mu.Unlock()
	out := map[leaseKey]bool{}
	for _, f := range files {
		p, _ := f.payload()
		if p.TorrentID != "" {
			out[leaseKey{p.Provider, p.TorrentID}] = true
		}
	}
	return out
}

// syncLeases refreshes a lease for every open torrent and drops this node's
// leases on torrents it no longer streams.
func (e *Engine) syncLeases(self string) {
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	db := e.svc.db
	open := e.openTorrents()
	expires := e.svc.now().Add(leaseTTL).Unix()
	for k := range open {
		if _, err := db.ExecContext(ctx, `INSERT INTO debrid_leases (provider_id, torrent_id, node_id, expires_at) VALUES (?, ?, ?, ?)
ON CONFLICT (provider_id, torrent_id, node_id) DO UPDATE SET expires_at = excluded.expires_at`, k.provider, k.torrent, self, expires); err != nil {
			e.log.Debug("debrid: refresh streaming lease", "err", err)
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT provider_id, torrent_id FROM debrid_leases WHERE node_id = ?`, self)
	if err != nil {
		return
	}
	var stale []leaseKey
	for rows.Next() {
		var k leaseKey
		if rows.Scan(&k.provider, &k.torrent) == nil && !open[k] {
			stale = append(stale, k)
		}
	}
	if err := rows.Err(); err != nil {
		e.log.Debug("debrid: list streaming leases", "err", err)
	}
	rows.Close()
	for _, k := range stale {
		if _, err := db.ExecContext(ctx, `DELETE FROM debrid_leases WHERE provider_id = ? AND torrent_id = ? AND node_id = ?`, k.provider, k.torrent, self); err != nil {
			e.log.Debug("debrid: delete stale streaming lease", "err", err)
		}
	}
}

type keepGuardKey struct{}

// A Keep reservation can be taken over until the add leaves. After that
// point the other node must use the item or reconcile the outstanding send.
type keepGuard struct {
	db                    *sql.DB
	provider, hash, token string
	now                   func() time.Time
	provision             bool
	fresh, settled        bool
	handedBack            bool // a claim taken over to reconcile was handed back (unreconcile): this request holds it
	log                   *slog.Logger
	// sentAt is the claimed_at (Unix seconds) the send recorded, 0 before
	// it left; it names this send when a deferred delete settles it.
	sentAt atomic.Int64
}

func clusterGuard(ctx context.Context) *keepGuard {
	g, _ := ctx.Value(keepGuardKey{}).(*keepGuard)
	return g
}

func (g *keepGuard) current(ctx context.Context) bool {
	if g == nil || g.token == "" {
		return true
	}
	var one int
	return g.db.QueryRowContext(ctx, `SELECT 1 FROM debrid_torrents WHERE provider_id=? AND info_hash=? AND claimed_by IN (?,?)`, g.provider, g.hash, g.token, "sent/"+g.token).Scan(&one) == nil
}

func (g *keepGuard) reconciling() bool {
	return g != nil && strings.HasPrefix(g.token, "reconcile/")
}

// A remembered ID can bypass the ordinary add claim. If a previous
// dispatch is still unresolved, take over its evidence even on this path.
// Debridge streams and Premiumize transfers can provision despite an ID.
func (s *Service) claimReuse(ctx context.Context, e *entry, hash string) (func(), error) {
	g := clusterGuard(ctx)
	if g == nil {
		return func() {}, nil
	}
	if !g.provision {
		var holder string
		err := g.db.QueryRowContext(ctx, `SELECT claimed_by FROM debrid_torrents WHERE provider_id=? AND info_hash=?
 AND (claimed_by LIKE 'keep/%' OR claimed_by LIKE 'sent/keep/%' OR claimed_by LIKE 'reconcile/%') AND claimed_at>=?`,
			g.provider, hash, s.now().Add(-keepSendWindow).Unix()).Scan(&holder)
		if errors.Is(err, sql.ErrNoRows) {
			return func() {}, nil
		}
		if err != nil {
			if core.KeepWork(ctx) || ctx.Err() != nil {
				return nil, err
			}
			s.log.Warn("debrid: check existing claim", "provider", displayName(e.config()), "err", err)
			return func() {}, nil
		}
		if strings.HasPrefix(holder, "keep/") {
			// A stream refresh can replace even an unsent Keep claim.
			if e.config().Kind != config.DebridDebridge && e.config().Kind != config.DebridPremiumize {
				return func() {}, nil
			}
			g.provision = true
		}
	}
	_, release, err := s.claimAdd(ctx, e, hash)
	return release, err
}

func guardDispatch(ctx context.Context) error {
	// An admitted Keep add takes its ticket's one add slot before any claim
	// write: a second add, or a context that is no longer the admitted
	// add's, is refused and the first send's evidence stays as it is.
	t := keepTicketOf(ctx)
	if t != nil {
		if err := t.claimAdd(ctx); err != nil {
			return err
		}
	}
	g := clusterGuard(ctx)
	if g.reconciling() && !g.unreconcile(ctx) {
		if t != nil {
			t.releaseAdd()
		}
		return errKeepUnconfirmed
	}
	if t != nil && g != nil && !strings.HasPrefix(g.token, "keep/") {
		// In a cluster an admitted add leaves only under its own add claim
		// (a remembered id, a plugin's included): never with none.
		t.releaseAdd()
		return t.deny(errKeepNoClaim)
	}
	if t != nil {
		// The checks first, so Authorize is not spent on an add that cannot
		// leave; Authorize before the sent claim, so no claim says sent
		// while the caller decides. The sent claim's write is conditional
		// on this node's own claim, so it is also the last database
		// ownership check: keepLastCheck after it reads memory only, and
		// beginDispatch is the commit.
		if err := t.localChecks(ctx); err != nil {
			t.releaseAdd()
			return err
		}
		if err := t.authorizeAdd(ctx, t.dispatch(ctx)); err != nil {
			return err
		}
	}
	if err := guardClaim(ctx, g); err != nil {
		return err
	}
	if err := keepLastCheck(ctx); err != nil {
		g.withdrawSend(ctx)
		return err
	}
	if o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner); o != nil {
		if err := o.beginDispatch(); err != nil {
			g.withdrawSend(ctx)
			return err
		}
	}
	keepDispatched(ctx)
	return nil
}

// withdrawSend undoes a sent claim whose add never left. A request that
// took the claim over meanwhile (to reconcile it, or that already released
// it as sent/keep/pending) holds the same claim time: it gets the claim
// back as an ordinary one, or the pending mark is cleared, so nothing holds
// the hash as if it had been sent.
func (g *keepGuard) withdrawSend(ctx context.Context) {
	if g == nil || !strings.HasPrefix(g.token, "keep/") {
		return
	}
	// The request's context may be cancelled already (a Play on this node
	// took the hash from Keep); the withdrawal must still happen.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := g.db.ExecContext(ctx, `UPDATE debrid_torrents SET
 claimed_by = CASE WHEN claimed_by=? THEN ? WHEN claimed_by LIKE 'reconcile/%' THEN substr(claimed_by, 11) ELSE '' END,
 claimed_at = CASE WHEN claimed_by=? THEN claimed_at WHEN claimed_by LIKE 'reconcile/%' THEN ? ELSE 0 END
WHERE provider_id=? AND info_hash=? AND (claimed_by=? OR (claimed_at=? AND (claimed_by LIKE 'reconcile/%' OR claimed_by='sent/keep/pending')))`,
		"sent/"+g.token, g.token, "sent/"+g.token, g.clock().Unix(), g.provider, g.hash, "sent/"+g.token, g.sentAt.Load())
	if err != nil && g.log != nil {
		g.log.Debug("debrid: withdraw unsent Keep add claim", "err", err)
	}
}

// unreconcile reports whether the send this request took over to reconcile
// was withdrawn before it left (withdrawSend handed the claim back as an
// ordinary one); if so the request goes on as that ordinary claim.
func (g *keepGuard) unreconcile(ctx context.Context) bool {
	plain := strings.TrimPrefix(g.token, "reconcile/")
	var one int
	if g.db.QueryRowContext(ctx, `SELECT 1 FROM debrid_torrents WHERE provider_id=? AND info_hash=? AND claimed_by=?`, g.provider, g.hash, plain).Scan(&one) != nil {
		return false
	}
	g.token, g.handedBack = plain, true
	return true
}

func (g *keepGuard) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func guardClaim(ctx context.Context, g *keepGuard) error {
	if g == nil || !strings.HasPrefix(g.token, "keep/") {
		return nil
	}
	at := g.clock().Unix()
	res, err := g.db.ExecContext(ctx, `UPDATE debrid_torrents SET claimed_by=?, claimed_at=? WHERE provider_id=? AND info_hash=? AND claimed_by=? AND (torrent_id='' OR ?=1)`, "sent/"+g.token, at, g.provider, g.hash, g.token, boolInt(g.provision))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return core.ErrBudgetExhausted
	}
	g.sentAt.Store(at)
	return nil
}

// settleDeleted settles this node's Keep send once a deferred delete of
// the item it may have made succeeded: nothing is left to reconcile. Only
// the evidence of this send is cleared, here or in the shared row (sent,
// or left pending at release), never another node's reconciliation.
func settleDeleted(ctx context.Context) {
	if o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner); o != nil {
		o.p.mu.Lock()
		if at, ok := o.p.keepSends[o.hash]; ok && o.sent && at.Equal(o.sentAt) {
			delete(o.p.keepSends, o.hash)
		}
		o.p.mu.Unlock()
	}
	if g := clusterGuard(ctx); g != nil && g.db != nil {
		if at := g.sentAt.Load(); at != 0 {
			_, _ = g.db.ExecContext(ctx, `UPDATE debrid_torrents SET claimed_by='', claimed_at=0 WHERE provider_id=? AND info_hash=? AND claimed_by IN (?,?) AND claimed_at=?`,
				g.provider, g.hash, "sent/"+g.token, "sent/keep/pending", at)
		}
	}
}
