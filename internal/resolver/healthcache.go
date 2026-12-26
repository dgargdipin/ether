package resolver

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/stream"
)

const (
	failedHealthTTL   = 2 * time.Minute
	failedUncachedTTL = 30 * time.Minute
)

// Failed sources are skipped briefly, so retries reach lower-ranked releases
// instead of probing the same DMCA'd articles again. This is not MarkBad: a new
// provider, a repair or a recovered feed can make the source usable later.
func (s *Service) noteFailedHealth(releaseID string) {
	if releaseID == "" {
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failedHealth == nil {
		s.failedHealth = make(map[string]time.Time)
	}
	if len(s.failedHealth) >= 10_000 {
		for id, at := range s.failedHealth {
			if now.Sub(at) >= failedHealthTTL {
				delete(s.failedHealth, id)
			}
		}
		if len(s.failedHealth) >= 10_000 {
			clear(s.failedHealth)
		}
	}
	s.failedHealth[releaseID] = now
}

func (s *Service) recentlyFailedHealth(releaseID string) bool {
	s.mu.RLock()
	at, ok := s.failedHealth[releaseID]
	s.mu.RUnlock()
	return ok && s.now().Sub(at) < failedHealthTTL
}

func uncachedTorrentKeys(rel core.Release) []string {
	var keys []string
	if rel.ID != "" {
		keys = append(keys, rel.ID)
	}
	if h := strings.ToLower(strings.TrimSpace(rel.InfoHash)); h != "" {
		keys = append(keys, "bt:"+h)
	}
	return keys
}

// noteUncachedTorrent remembers a confirmed debrid cache miss briefly so
// repeated Plays with an already-prepared fallback do not re-run provider
// trial adds for the same higher-ranked uncached release on every start.
func (s *Service) noteUncachedTorrent(rel core.Release) {
	if s == nil || protocolOf(rel) != core.ProtocolTorrent || rel.OpensOnDemand() {
		return
	}
	keys := uncachedTorrentKeys(rel)
	if len(keys) == 0 {
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failedUncached == nil {
		s.failedUncached = make(map[string]time.Time)
	}
	if len(s.failedUncached) >= 10_000 {
		for k, at := range s.failedUncached {
			if now.Sub(at) >= failedUncachedTTL {
				delete(s.failedUncached, k)
			}
		}
		if len(s.failedUncached) >= 10_000 {
			clear(s.failedUncached)
		}
	}
	for _, k := range keys {
		s.failedUncached[k] = now
	}
}

func (s *Service) recentlyUncachedTorrent(rel core.Release) bool {
	if s == nil || protocolOf(rel) != core.ProtocolTorrent || rel.OpensOnDemand() {
		return false
	}
	s.cfgMu.RLock()
	hasLocal := s.localCacheHas
	s.cfgMu.RUnlock()
	if hasLocal != nil && rel.ID != "" && hasLocal(rel.ID) {
		return false
	}
	now := s.now()
	s.mu.RLock()
	for _, k := range uncachedTorrentKeys(rel) {
		if at, ok := s.failedUncached[k]; ok && now.Sub(at) < failedUncachedTTL {
			s.mu.RUnlock()
			return true
		}
	}
	s.mu.RUnlock()
	if rel.InfoHash != "" {
		s.route.mu.Lock()
		signals, ok := s.route.signals.(interface{ KnownUncached(string) bool })
		s.route.mu.Unlock()
		if ok && signals.KnownUncached(rel.InfoHash) {
			return true
		}
	}
	return false
}

func titleSourceKeys(titleKey core.RatingKey, rel core.Release) []string {
	if !titleKey.Valid() {
		return nil
	}
	var keys []string
	if rel.ID != "" {
		keys = append(keys, versionSourceKey(titleKey, rel.ID))
	}
	if h := strings.ToLower(strings.TrimSpace(rel.InfoHash)); h != "" {
		keys = appendUniqueKey(keys, versionSourceKey(titleKey, "bt:"+h))
	}
	return keys
}

func (s *Service) recentlyFailedForTitle(titleKey core.RatingKey, rel core.Release) bool {
	if s == nil || !titleKey.Valid() {
		return false
	}
	for _, k := range titleSourceKeys(titleKey, rel) {
		if s.recentlyFailedHealth(k) || s.recentlyFailedGrabKey(k) {
			return true
		}
	}
	return false
}

func init() {
	store.Register("resolver", 2, `
CREATE TABLE resolver_verified (
  release_id TEXT PRIMARY KEY,
  checked_at INTEGER NOT NULL
);`)
	// Version 0 records predate per-volume sampling. Leave them in place and
	// recheck lazily when requested.
	store.Register("resolver", 6, `ALTER TABLE resolver_verified ADD COLUMN sample_version INTEGER NOT NULL DEFAULT 0;`)
	store.Register("resolver", 19, `
ALTER TABLE resolver_verified ADD COLUMN generation BIGINT NOT NULL DEFAULT 0;
CREATE TABLE resolver_verification_generation (
  scope TEXT PRIMARY KEY,
  generation BIGINT NOT NULL
);`)
}

// checkHealth runs the health checker unless the release passed a check
// within healthTTL. Health checks dominate time-to-playable, and a release
// that was fine an hour ago almost always still is; if it isn't, playback
// fails over mid-stream and MarkBad drops it from the cache.
func (s *Service) checkHealth(ctx context.Context, releaseID string, nzb []byte) (bool, error) {
	ok, _, err := s.checkHealthCached(ctx, releaseID, nzb)
	return ok, err
}

// checkHealthCached is checkHealth that also reports whether the answer
// came from the verified cache rather than a check that just ran.
func (s *Service) checkHealthCached(ctx context.Context, releaseID string, nzb []byte) (ok, cached bool, err error) {
	return s.checkHealthCachedKeys(ctx, releaseID, []string{releaseID}, nzb)
}

func (s *Service) checkHealthCachedKeys(ctx context.Context, releaseID string, verifyKeys []string, nzb []byte) (ok, cached bool, err error) {
	if s.health == nil {
		return true, true, nil
	}
	if len(verifyKeys) == 0 && releaseID != "" {
		verifyKeys = []string{releaseID}
	}
	if s.recentlyVerifiedKeys(ctx, verifyKeys) {
		return true, true, nil
	}
	keys := appendUniqueKey(slices.Clone(verifyKeys), exactPlaybackHealthKey(releaseID, nzb))
	snapshot := s.captureVerification(keys)
	ok, err = s.runHealthCheck(ctx, releaseID, nzb, snapshot[releaseID])
	if ok && err == nil && !core.StagedHealthFrom(ctx).Started() && ctx.Value(speculativeHealthKey{}) == nil {
		s.markVerifiedSnapshot(ctx, keys, snapshot)
	}
	return ok, false, err
}

func exactPlaybackHealthKey(releaseID string, payload []byte) string {
	return fmt.Sprintf("playback-payload:%s:%x", releaseID, sha256.Sum256(payload))
}

type playbackHealthKey struct {
	releaseID  string
	payload    [sha256.Size]byte
	pinned     bool
	generation *verificationGeneration
}

// runHealthCheck shares overlapping foreground checks of the exact payload.
// A canceled leading check hands ownership back to a caller still waiting.
func (s *Service) runHealthCheck(ctx context.Context, releaseID string, payload []byte, generation *verificationGeneration) (bool, error) {
	check := func(ctx context.Context) (bool, error) {
		return core.CheckReleaseHealth(ctx, s.health, releaseID, payload)
	}
	if core.StagedHealthFrom(ctx) != nil || !playbackSearch(ctx) || releaseID == "" {
		return check(ctx)
	}
	key := playbackHealthKey{releaseID, sha256.Sum256(payload), core.IsOwnerPinnedRelease(ctx, releaseID), generation}
	ran := false
	ok, err := s.healthFlights.Do(ctx, key, func(ctx context.Context) (bool, error) {
		ran = true
		return check(ctx)
	})
	if !ran && core.HasObfuscatedHealthBudget(ctx) && err == context.DeadlineExceeded && ctx.Err() == err {
		// An overlapping check may still be planning this payload. This
		// waiter has no layout verdict to justify an unverified fallback.
		err = errors.Join(core.ErrSourceLayoutUnknown, err)
	}
	return ok, err
}

// VerifyPlaybackResolution admits payloads acquired outside normal ranked
// validation, including optimistic starts and direct failover alternates.
func (s *Service) VerifyPlaybackResolution(ctx context.Context, res *core.Resolution) error {
	ctx = context.WithValue(ctx, requestBookkeepingKey{}, true)
	if res.HealthVerified || s.health == nil {
		return nil
	}
	id := res.Release.ID
	rel := res.Release
	usenet := protocolOf(rel) == core.ProtocolUsenet
	if s.ExecutableRelease(res.Release) {
		return core.ErrNotMediaFile
	}
	if usenet && rel.ContentID == "" {
		rel.ContentID = nzb.ContentID(res.NZB)
	}
	bad := s.isBadRelease(rel) || s.recentlyFailedRelease(rel)
	if !core.IsOwnerPinnedRelease(ctx, id) {
		if bad {
			return core.ErrArticleMissing
		}
		if err := s.checkReleaseChoice(ctx, rel, res.NZB); err != nil {
			return err
		}
	}
	if bad {
		// A manual retry after a known failure needs a fresh verdict.
		ok, err := s.runHealthCheck(ctx, id, res.NZB, nil)
		if !ok && err == nil {
			err = core.ErrArticleMissing
		}
		return err
	}
	keys := []string{exactPlaybackHealthKey(id, res.NZB)}
	if usenet && core.ReleaseEvidenceFrom(ctx) == nil {
		ctx, _ = core.WithReleaseEvidence(ctx)
	}
	started := time.Now()
	ok, cached, err := s.checkHealthCachedKeys(ctx, id, keys, res.NZB)
	if err != nil {
		missing := errors.Is(err, core.ErrArticleMissing)
		confirmedAbsent := errors.Is(err, core.ErrSampledArticlesAbsent)
		if !cached && usenet && missing {
			core.ReportMissingUsenetCheck(ctx, id, time.Since(started))
		}
		if usenet && (ctx.Err() == nil || confirmedAbsent) &&
			!core.IsSpeculative(ctx) && !core.IsBackgroundCheck(ctx) && !core.IsBackgroundAnalysis(ctx) &&
			!core.IsOwnerPinnedRelease(ctx, id) && ctx.Value(speculativeHealthKey{}) == nil &&
			(errors.Is(err, stream.ErrIncomplete) || missing || errors.Is(err, core.ErrNotMediaFile)) {
			var extraKeys []string
			if confirmedAbsent && id != "" {
				rel, extraKeys = s.learnReleaseContent(ctx, res.Title, rel, res.NZB)
			}
			s.recordUsenetVerdict(rel, res.NZB, false, err.Error())
			s.recordFailedValidation(ctx, rel, validation{err: err, healthChecked: true, extraContentKeys: extraKeys})
			if confirmedAbsent && id != "" {
				// The existing bookkeeping queue detaches the write from
				// the check deadline and lets playback try its next copy.
				s.persistWrite(ctx, func(ctx context.Context) error {
					return s.MarkBad(ctx, id, err.Error())
				})
			}
		}
		return err
	}
	if !ok {
		return core.ErrArticleMissing
	}
	return nil
}

// CheckDeferredPlaybackHealth queues a full verdict after a successful
// opening read, using the existing post-start budget and provider priority.
func (s *Service) CheckDeferredPlaybackHealth(res *core.Resolution) {
	if res != nil && res.DeferredPlaybackHealth && !res.HealthVerified {
		s.optimisticCheck(res.Release, res.NZB)
	}
}

// A verified payload's scope is its release ID. The final colon separates
// the hash, so release IDs can themselves contain colons.
func verificationScope(key string) string {
	if suffix, ok := strings.CutPrefix(key, "playback-payload:"); ok {
		if sep := strings.LastIndexByte(suffix, ':'); sep > 0 && len(suffix)-sep-1 == sha256.Size*2 {
			return suffix[:sep]
		}
	}
	return key
}

type verificationGeneration struct {
	durable int64
}

type verificationEntry struct {
	scope *verificationGeneration
	at    time.Time // history, even when too old to grant trust
	miss  time.Time
}

func (s *Service) rememberVerificationScopeLocked(scope string, generation int64) *verificationGeneration {
	if current := s.verificationScopes[scope]; current != nil && current.durable == generation {
		return current
	}
	boundMap(s.verificationScopes, maxVerifiedEntries, func(*verificationGeneration) bool { return false })
	current := &verificationGeneration{durable: generation}
	s.verificationScopes[scope] = current
	return current
}

func (s *Service) captureVerification(keys []string) map[string]*verificationGeneration {
	if s.healthTTL <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := make(map[string]*verificationGeneration, len(keys))
	for _, key := range keys {
		scope := verificationScope(key)
		if key == "" || s.verificationRevoking[scope] > 0 {
			continue
		}
		current := s.verificationScopes[scope]
		if current == nil {
			current = s.rememberVerificationScopeLocked(scope, 0)
		}
		snapshot[scope] = current
	}
	return snapshot
}

// markVerified records a passed health check for the verified cache.
func (s *Service) markVerified(ctx context.Context, key string) {
	s.markVerifiedKeys(ctx, []string{key})
}

func (s *Service) markVerifiedSnapshot(ctx context.Context, keys []string, snapshot map[string]*verificationGeneration) {
	now := s.now()
	for _, key := range keys {
		scope := verificationScope(key)
		generation := snapshot[scope]
		if generation == nil {
			continue
		}
		s.mu.Lock()
		if s.verificationScopes[scope] != generation || s.verificationRevoking[scope] > 0 {
			s.mu.Unlock()
			continue
		}
		s.boundVerifiedLocked(now)
		s.verified[key] = verificationEntry{scope: generation, at: now}
		delete(s.failedHealth, key)
		delete(s.failedUncached, key)
		delete(s.failedGrabs, key)
		s.mu.Unlock()
		if s.db == nil {
			continue
		}
		s.persistWrite(ctx, func(ctx context.Context) error {
			s.mu.RLock()
			current := s.verificationScopes[scope] == generation && s.verificationRevoking[scope] == 0
			s.mu.RUnlock()
			if !current {
				return nil
			}
			// The peer may have revoked this scope without its hint reaching
			// us yet. Readers also join on generation, covering a PostgreSQL
			// writer whose snapshot predates a concurrent revocation.
			result, err := s.db.ExecContext(ctx, `
INSERT INTO resolver_verified(release_id, checked_at, sample_version, generation)
SELECT CAST(? AS TEXT), CAST(? AS BIGINT), 1, CAST(? AS BIGINT) WHERE COALESCE((SELECT generation FROM resolver_verification_generation WHERE scope=?), 0)=?
ON CONFLICT(release_id) DO UPDATE SET checked_at=excluded.checked_at, sample_version=excluded.sample_version, generation=excluded.generation
WHERE resolver_verified.generation <= excluded.generation`, key, now.Unix(), generation.durable, scope, generation.durable)
			if err == nil {
				if n, err := result.RowsAffected(); err == nil && n == 0 {
					s.mu.Lock()
					if s.verificationScopes[scope] == generation {
						s.dropVerificationScopeLocked(scope)
					}
					s.mu.Unlock()
				}
			}
			return err
		})
	}
}

type verificationAge uint8

const (
	verificationExpired verificationAge = iota
	verificationFresh
	verificationFuture
)

// Zero skew tolerance: a success after the current clock cannot grant
// trust or shorten a staged sample.
func classifyVerification(now, at time.Time, window time.Duration) verificationAge {
	switch {
	case at.After(now):
		return verificationFuture
	case at.IsZero() || now.Sub(at) >= window:
		return verificationExpired
	default:
		return verificationFresh
	}
}

const verifiedMissTTL = 2 * time.Minute

func (s *Service) recentlyVerified(ctx context.Context, id string) bool {
	return !s.verifiedAmongAt(ctx, []string{id}, s.now(), s.healthTTL)[id].IsZero()
}

func (s *Service) verifiedAmong(ctx context.Context, ids []string) map[string]bool {
	out := make(map[string]bool)
	for id := range s.verifiedAmongAt(ctx, ids, s.now(), s.healthTTL) {
		out[id] = true
	}
	return out
}

// verifiedAmongAt reads successes in batches. The caller selects the trust
// or history window. An expired pass remains available to the history
// caller while the short miss TTL limits repeated trust lookups.
func (s *Service) verifiedAmongAt(ctx context.Context, ids []string, now time.Time, window time.Duration) map[string]time.Time {
	if s.healthTTL <= 0 || len(ids) == 0 {
		return nil
	}
	out := make(map[string]time.Time, len(ids))
	var missing []string
	hits := make(map[string]*verificationGeneration)
	s.mu.RLock()
	epoch := s.verificationEpoch
	for _, id := range ids {
		scope := verificationScope(id)
		if id == "" || s.verificationRevoking[scope] > 0 {
			continue
		}
		entry := s.verified[id]
		if entry.scope != s.verificationScopes[scope] {
			entry = verificationEntry{}
		}
		if classifyVerification(now, entry.at, window) == verificationFresh {
			out[id] = entry.at
			hits[id] = entry.scope
		} else if classifyVerification(now, entry.miss, verifiedMissTTL) != verificationFresh {
			missing = append(missing, id)
		}
	}
	s.mu.RUnlock()
	if s.db == nil || len(missing) == 0 {
		return out
	}

	slices.Sort(missing)
	missing = slices.Compact(missing)
	// A page of cards reads its stamps once; later ranking passes in the
	// request take them from the page.
	page := requestReleaseFactsPage(ctx)
	missing = page.verifiedRead(missing, epoch, now, window, out, hits)
	if len(missing) != 0 && !s.loadVerificationMisses(ctx, missing, now, window, epoch, out, hits, page) {
		core.NoteKeepEvidenceGap(ctx)
	}

	s.mu.RLock()
	for id, generation := range hits {
		if s.verificationScopes[verificationScope(id)] != generation {
			delete(out, id)
		}
	}
	s.mu.RUnlock()
	return out
}

// loadVerificationMisses reads all missing release IDs and revocation scopes
// in one statement, independent of the number of cards sharing the lookup.
// It reports false when the read failed or raced a revocation; the caller
// records the evidence gap.
func (s *Service) loadVerificationMisses(ctx context.Context, missing []string, now time.Time, window time.Duration, epoch uint64, out map[string]time.Time, hits map[string]*verificationGeneration, page *releaseFactsPage) bool {
	pairs := make([][2]string, len(missing))
	for i, id := range missing {
		pairs[i] = [2]string{id, verificationScope(id)}
	}
	encoded, err := json.Marshal(pairs)
	if err != nil {
		return false
	}
	source := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]') FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		source = `SELECT value->>0,value->>1 FROM json_array_elements(CAST(? AS JSON))`
	}
	rows, err := s.db.QueryContext(ctx, `
WITH wanted(id, scope) AS (`+source+`)
SELECT wanted.id, COALESCE(g.generation, 0), v.checked_at
FROM wanted
LEFT JOIN resolver_verification_generation g ON g.scope=wanted.scope
LEFT JOIN resolver_verified v ON v.release_id=wanted.id AND v.sample_version=1 AND v.generation=COALESCE(g.generation, 0)`, string(encoded))
	if err != nil {
		return false
	}
	type record struct {
		id         string
		generation int64
		unix       sql.NullInt64
	}
	found := make([]record, 0, len(missing))
	for rows.Next() {
		var r record
		if err = rows.Scan(&r.id, &r.generation, &r.unix); err != nil {
			break
		}
		found = append(found, r)
	}
	if closeErr := rows.Close(); err != nil || closeErr != nil || rows.Err() != nil || ctx.Err() != nil {
		return false
	}
	s.mu.Lock()
	if epoch != s.verificationEpoch {
		s.mu.Unlock()
		clear(out)
		return false
	}
	for _, r := range found {
		scope := verificationScope(r.id)
		current := s.verificationScopes[scope]
		if current != nil && current.durable > r.generation {
			continue
		}
		current = s.rememberVerificationScopeLocked(scope, r.generation)
		entry := s.verified[r.id]
		if entry.scope != current {
			entry = verificationEntry{scope: current}
		}
		if r.unix.Valid {
			at := time.Unix(r.unix.Int64, 0)
			if classifyVerification(now, at, window) != verificationFuture &&
				(at.After(entry.at) || classifyVerification(now, entry.at, window) == verificationFuture) {
				entry.at = at
			}
		}
		if classifyVerification(now, entry.at, window) == verificationFresh {
			out[r.id] = entry.at
			hits[r.id] = current
		}
		if classifyVerification(now, entry.at, s.healthTTL) == verificationFresh {
			entry.miss = time.Time{}
		} else {
			entry.miss = now
		}
		s.boundVerifiedLocked(now)
		s.verified[r.id] = entry
		page.recordVerified(epoch, r.id, entry.at, current)
	}
	s.mu.Unlock()
	return true
}

// dropVerificationScopeLocked also drops every exact payload verdict under
// this scope in constant time. A queued write holds the retired pointer.
func (s *Service) dropVerificationScopeLocked(scope string) {
	delete(s.verificationScopes, scope)
	delete(s.verified, scope)
	s.verificationEpoch++
}

func (s *Service) revokeVerification(ctx context.Context, scope string) error {
	s.mu.Lock()
	if s.verificationRevoking == nil {
		s.verificationRevoking = make(map[string]int)
	}
	s.verificationRevoking[scope]++
	s.dropVerificationScopeLocked(scope)
	s.mu.Unlock()

	var generation int64
	var err error
	if s.db != nil {
		err = s.db.QueryRowContext(ctx, `
INSERT INTO resolver_verification_generation(scope, generation) VALUES (?, 1)
ON CONFLICT(scope) DO UPDATE SET generation=resolver_verification_generation.generation+1
RETURNING generation`, scope).Scan(&generation)
	}
	s.mu.Lock()
	s.verificationRevoking[scope]--
	if s.verificationRevoking[scope] == 0 {
		delete(s.verificationRevoking, scope)
	}
	s.verificationEpoch++
	if current := s.verificationScopes[scope]; err == nil && (current == nil || generation > current.durable) {
		s.rememberVerificationScopeLocked(scope, generation)
	}
	s.mu.Unlock()
	if err == nil {
		s.notify("verification:" + scope)
	}
	return err
}

func (s *Service) forgetVerified(ctx context.Context, releaseID string) error {
	if s.invalidated != nil {
		s.invalidated(ctx, releaseID)
	}
	return s.revokeVerification(ctx, releaseID)
}

// Forget retires in-flight prepared and warm passes by identity. These passes
// can remain valid after ordinary eviction of the shared verification cache.
func (s *Service) noteForgotPlayback(scope string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forgotPlaybackAt == nil {
		s.forgotPlaybackAt = make(map[string]time.Time)
	}
	if at.After(s.forgotPlaybackAt[scope]) {
		s.forgotPlaybackAt[scope] = at
	}
}

func (s *Service) playbackPassForgotten(keys []string, issued time.Time) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, key := range keys {
		if at := s.forgotPlaybackAt[verificationScope(key)]; !at.IsZero() && !issued.After(at) {
			return true
		}
	}
	return false
}

// Callers hold s.mu.
func (s *Service) boundVerifiedLocked(now time.Time) {
	history := max(s.healthTTL, maxQuickRecheckRetention)
	boundMap(s.verified, maxVerifiedEntries, func(entry verificationEntry) bool {
		return classifyVerification(now, entry.at, history) != verificationFresh &&
			classifyVerification(now, entry.miss, verifiedMissTTL) != verificationFresh
	})
}
