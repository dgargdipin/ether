package ratings

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

type refreshState struct {
	source   sourceFingerprint
	revision uint64
	users    int
}

func (s *refreshState) update(source sourceFingerprint) {
	if s.source != source {
		s.source = source
		s.revision++
	}
}

type refreshKey struct {
	key        core.RatingKey
	generation uint64
	revision   uint64
	state      *refreshState
}

type lookupResult struct {
	badges    []Badge
	checked   bool
	backupErr *ProviderError
}

const retryDelay = 15 * time.Minute

// Refresh uses a current cached result when available. Concurrent work for
// the same identity is shared with the queue, scheduler and owner rechecks.
func (s *Service) Refresh(ctx context.Context, t *core.Title) ([]Badge, error) {
	return s.refresh(ctx, t, false)
}

func (s *Service) refresh(ctx context.Context, t *core.Title, recheck bool) ([]Badge, error) {
	return s.coordinate(ctx, t, recheck, false)
}

func (s *Service) refreshQueued(ctx context.Context, t *core.Title) ([]Badge, error) {
	return s.coordinate(ctx, t, false, true)
}

func (s *Service) coordinate(ctx context.Context, t *core.Title, recheck, queued bool) ([]Badge, error) {
	if t == nil {
		return nil, nil
	}
	title := *t
	source := sourceOf(&title)
	s.qmu.Lock()
	if pending, exists := s.queued[t.Key]; exists {
		if queued && source != sourceOf(&pending) {
			s.qmu.Unlock()
			return nil, nil
		}
		if !queued {
			s.queued[t.Key] = title
		}
	}
	key := refreshKey{key: t.Key, generation: s.generation}
	state := s.active[t.Key]
	if state == nil {
		state = &refreshState{source: source}
		s.active[t.Key] = state
	}
	state.update(source)
	state.users++
	key.state, key.revision = state, state.revision
	s.qmu.Unlock()
	defer func() {
		s.qmu.Lock()
		state.users--
		if state.users == 0 {
			delete(s.active, key.key)
		}
		s.qmu.Unlock()
	}()

	cfg, err := readSettings(reqmemo.With(ctx), s.db, s.o.Sealer)
	if err != nil || !cfg.Enabled {
		return nil, err
	}
	do := func(ctx context.Context) (lookupResult, error) {
		return s.refreshTitle(ctx, &title, key, cfg, recheck)
	}
	result, err := s.flights.Do(ctx, key, do)
	// An owner recheck can join a cache-only flight. In that case it still
	// owes the owner a lookup. A shared fetch already satisfies the recheck.
	for recheck && err == nil && !result.checked {
		result, err = s.flights.Do(ctx, key, do)
	}
	if err == nil && result.backupErr != nil && ctx.Value(maintenanceLookup{}) != nil {
		err = result.backupErr
	}
	return result.badges, err
}

func (s *Service) current(key refreshKey) bool {
	s.qmu.Lock()
	defer s.qmu.Unlock()
	return s.generation == key.generation && key.state.revision == key.revision
}

func (s *Service) applyPending(ctx context.Context, key refreshKey, provider string, row cacheRow) (cacheRow, error) {
	if !row.entry.Pending || row.entry.Certification == nil || s.o.Certification == nil {
		return row, nil
	}
	s.publication.Lock()
	defer s.publication.Unlock()
	if !s.current(key) {
		return row, nil
	}
	return s.applyCertification(ctx, key.key, provider, row)
}

func (s *Service) applyCertification(ctx context.Context, key core.RatingKey, provider string, row cacheRow) (cacheRow, error) {
	cert := row.entry.Certification
	if err := s.o.Certification(ctx, key, cert.Label, cert.Provider); err != nil {
		return row, err
	}
	entry := row.entry
	entry.Pending = false
	next, err := s.writeCache(ctx, key, provider, row, entry, row.updated)
	if !next.exists {
		return row, err
	}
	return next, err
}

func (s *Service) refreshTitle(ctx context.Context, t *core.Title, key refreshKey, cfg Settings, recheck bool) (lookupResult, error) {
	if !s.current(key) {
		return lookupResult{checked: true}, nil
	}
	provider := cacheProvider(cfg)
	row, err := s.readCache(ctx, t.Key, provider)
	if err != nil {
		return lookupResult{}, err
	}
	source := sourceOf(t)
	if row.entry.Source != nil && *row.entry.Source == source {
		row, err = s.applyPending(ctx, key, provider, row)
		if err != nil {
			return lookupResult{badges: row.entry.Badges}, err
		}
	}
	fresh := row.fresh(cfg, source, s.o.Now())
	retryBackup := fresh && row.entry.BackupRetryAt != 0
	if !recheck && fresh && (!retryBackup || s.o.Now().Unix() < row.entry.BackupRetryAt) {
		return lookupResult{badges: row.entry.Badges}, nil
	}

	entry := cacheEntry{Source: &source, Badges: []Badge{}}
	updated := s.o.Now().Unix()
	primaryEligible := eligible(t, cfg.Provider)
	skipPrimary := !recheck && retryBackup
	if skipPrimary {
		entry, updated = row.entry, row.updated
	} else if primaryEligible {
		badges, label, _, err := s.lookup(ctx, t, key, cfg.Provider, cfg.APIKey)
		if err != nil {
			return lookupResult{checked: true}, err
		}
		entry.Badges = append(entry.Badges, badges...)
		s.setCertification(&entry, t, label, cfg.Provider)
	}

	var backupErr *ProviderError
	backupEligible := eligible(t, cfg.BackupProvider) &&
		(needsBackup(cfg, entry.Badges) || s.needsPosterBackup(ctx, cfg.BackupProvider, entry.Badges))
	if backupEligible {
		extra, label, pausedUntil, err := s.lookup(ctx, t, key, cfg.BackupProvider, cfg.BackupAPIKey)
		if err != nil {
			if ctx.Err() != nil {
				return lookupResult{checked: true}, ctx.Err()
			}
			if !primaryEligible {
				return lookupResult{checked: true}, err
			}
			errors.As(err, &backupErr)
			entry.BackupRetryAt = s.o.Now().Add(retryDelay).Unix()
			if pausedUntil.Unix() > entry.BackupRetryAt {
				entry.BackupRetryAt = pausedUntil.Unix()
			}
		} else {
			entry.BackupRetryAt = 0
			entry.Badges = slices.Clone(entry.Badges)
			for _, b := range extra {
				if !hasBadge(entry.Badges, b.Source) {
					entry.Badges = append(entry.Badges, b)
				}
			}
			if entry.Certification == nil {
				s.setCertification(&entry, t, label, cfg.BackupProvider)
			}
		}
	}
	if !primaryEligible && !backupEligible {
		return lookupResult{checked: true}, nil
	}

	result := lookupResult{badges: entry.Badges, checked: !skipPrimary, backupErr: backupErr}
	s.publication.Lock()
	defer s.publication.Unlock()
	if !s.current(key) {
		return result, nil
	}
	next, err := s.writeCache(ctx, t.Key, provider, row, entry, updated)
	if err == nil && next.exists && entry.Pending && s.current(key) {
		_, err = s.applyCertification(ctx, t.Key, provider, next)
	}
	return result, err
}

func hasBadge(badges []Badge, source string) bool {
	return slices.ContainsFunc(badges, func(b Badge) bool { return b.Source == source })
}

func needsBackup(cfg Settings, badges []Badge) bool {
	for _, source := range []string{cfg.Critic, cfg.Audience} {
		if source != "" && source != "none" && !hasBadge(badges, source) {
			return true
		}
	}
	return false
}

func (s *Service) needsPosterBackup(ctx context.Context, provider string, badges []Badge) bool {
	if s.o.PosterSources == nil {
		return false
	}
	for _, id := range s.o.PosterSources(ctx) {
		if suppliesPosterRating(provider, id) && !hasBadge(badges, id) {
			return true
		}
	}
	return false
}

func (s *Service) setCertification(entry *cacheEntry, t *core.Title, label, provider string) {
	if s.o.Certification != nil && (t.Type == core.TypeMovie || t.Type == core.TypeShow) &&
		contentrating.Lookup("US", label) != contentrating.Unrated {
		entry.Certification = &certification{Label: label, Provider: provider}
		entry.Pending = true
	}
}

func (s *Service) lookup(ctx context.Context, t *core.Title, key refreshKey, provider, apiKey string) ([]Badge, string, time.Time, error) {
	s.qmu.Lock()
	pause := s.cooldown[provider]
	s.qmu.Unlock()
	if pause != nil && (pause.RetryAt.IsZero() || s.o.Now().Before(pause.RetryAt)) {
		return nil, "", pause.RetryAt, pause
	}
	reply, err := s.fetchProvider(ctx, t, provider, apiKey)
	failure := reply.dailyPause
	if err != nil {
		errors.As(err, &failure)
	}
	if failure == nil || failure.Code == ProviderUnavailable {
		return reply.badges, reply.certification, time.Time{}, err
	}

	s.qmu.Lock()
	pause = s.cooldown[provider]
	if key.generation == s.generation && (pause == nil ||
		(!pause.RetryAt.IsZero() && (failure.RetryAt.IsZero() || pause.RetryAt.Before(failure.RetryAt)))) {
		s.cooldown[provider] = failure
	}
	s.qmu.Unlock()
	return reply.badges, reply.certification, failure.RetryAt, err
}
