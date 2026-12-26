package collections

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/homepublish"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

const providerOutputKind = "watch-providers-v1"
const providerRefreshTTL = time.Hour
const providerRetryDelay = time.Minute

func providerRuleFingerprint(sp core.CollectionSpec, region string) [32]byte {
	// A rule's fetch also depends on its collection's media type, match
	// mode and sibling air date rules pushed down into TMDB Discover.
	configuration, _ := json.Marshal(struct {
		Media, Match, Region string
		Rules, Exclude       []core.CollectionRule
	}{sp.MediaType, sp.Match, region, sp.Rules, sp.Exclude})
	return sha256.Sum256(configuration)
}

type providerOutput struct {
	Fingerprint [32]byte
	Keys        map[core.RatingKey]bool
}

func (s *Service) publishedProviderSet(ctx context.Context, sp core.CollectionSpec, index int, r *rule, include bool, rules []*rule) (map[core.RatingKey]bool, bool) {
	scope := fmt.Sprintf("%s:%d", sp.ID, index)
	concrete := *r
	concrete.region = s.region(r.region)
	fingerprint := providerRuleFingerprint(sp, concrete.region)
	type result struct {
		output providerOutput
		stamp  homepublish.Stamp
	}
	saved, err := reqmemo.Do(ctx, fmt.Sprintf("collections:watch-providers:%s:%x", scope, fingerprint), func() (result, error) {
		var saved result
		var err error
		saved.stamp, err = homepublish.Read(ctx, s.db, providerOutputKind, scope, 0, &saved.output)
		return saved, err
	})
	if err != nil {
		return nil, false
	}
	have := saved.stamp.Revision != 0 && saved.output.Fingerprint == fingerprint
	if s.api.configured() && (!have || s.now().Sub(saved.stamp.At) >= providerRefreshTTL) {
		s.queueProviderRefresh(scope, fingerprint, sp, &concrete, include, rules)
	}
	return saved.output.Keys, have
}

func (s *Service) queueProviderRefresh(scope string, fingerprint [32]byte, sp core.CollectionSpec, r *rule, include bool, rules []*rule) {
	retryKey := fmt.Sprintf("%s:%x", scope, fingerprint)
	s.mu.Lock()
	now := time.Now()
	if next := s.providerRefresh[retryKey]; now.Before(next) || len(s.providerRefresh) >= 64 && !s.trimProviderRefresh(now) {
		s.mu.Unlock()
		return
	}
	if s.providerRefresh == nil {
		s.providerRefresh = make(map[string]time.Time)
	}
	s.providerRefresh[retryKey] = now.Add(providerRetryDelay)
	s.mu.Unlock()
	s.background.Start(func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(store.WithBackgroundDB(ctx), s.buildBudget)
		defer cancel()
		gate := s.remoteBuildGate()
		select {
		case gate <- struct{}{}:
			defer func() { <-gate }()
		case <-ctx.Done():
			return
		}
		unlock, acquired, err := store.TrySessionLock(ctx, s.db, "home-providers:"+scope)
		if err != nil || !acquired {
			return
		}
		if unlock != nil {
			defer unlock()
		}
		var prior providerOutput
		stamp, err := homepublish.Read(ctx, s.db, providerOutputKind, scope, 0, &prior)
		if err != nil || stamp.Revision != 0 && prior.Fingerprint == fingerprint && s.now().Sub(stamp.At) < providerRefreshTTL {
			return
		}
		set, _, complete := s.providerSet(ctx, &sp, r, include, rules, func(msg string, args ...any) {
			s.log.Debug("watch-provider refresh", "collection", sp.ID, "detail", fmt.Sprintf(msg, args...))
		})
		if complete {
			if _, err := homepublish.Publish(ctx, s.db, providerOutputKind, scope, s.now(), providerOutput{Fingerprint: fingerprint, Keys: set}); err != nil {
				s.log.Debug("publish watch-provider set", "collection", sp.ID, "err", err)
			}
		}
	})
}

func (s *Service) trimProviderRefresh(now time.Time) bool {
	for key, next := range s.providerRefresh {
		if !now.Before(next) {
			delete(s.providerRefresh, key)
		}
	}
	return len(s.providerRefresh) < 64
}
