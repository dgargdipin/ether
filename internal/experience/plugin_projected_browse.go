package experience

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

type pluginProjectedPredicateKey struct{}

// ProjectedPluginPredicate is a host-compiled condition for a plugin library.
type ProjectedPluginPredicate struct {
	Where            string
	Args             []any
	Oldest, Upcoming time.Time
	Complete         bool
}

type projectedPredicateScope struct {
	library core.LibraryID
	rule    ProjectedPluginPredicate
}

// PluginProjectedPredicate returns the host-compiled viewer predicate for a
// scoped browse. Protocol requests cannot supply SQL.
func PluginProjectedPredicate(ctx context.Context, library core.LibraryID) ProjectedPluginPredicate {
	p, _ := ctx.Value(pluginProjectedPredicateKey{}).(projectedPredicateScope)
	if p.library != library {
		return ProjectedPluginPredicate{}
	}
	return p.rule
}

func (s *Service) pluginProjectedBrowseContext(ctx context.Context, v *core.User, lib core.Library, q frontend.ItemQuery) context.Context {
	if core.ExactListingTotal(ctx) && v != nil {
		sink, canCompile := s.d.PluginLibraries.(interface {
			CompilePluginListing(context.Context, core.Library, frontend.ItemQuery, libraryfilter.PluginTitlePolicy) (ProjectedPluginPredicate, bool)
		})
		provider, known := s.d.Visibility.Policy.(interface {
			PluginTitleCataloguePolicy(*core.User) libraryfilter.PluginTitlePolicy
		})
		if canCompile && known && s.d.PageExclusions != nil {
			ex := s.d.PageExclusions(ctx, v, s.d.PluginLibraries.RootMediaType(ctx, lib))
			if ex.Err == nil {
				policy := provider.PluginTitleCataloguePolicy(v)
				policy.RatingCap, policy.HiddenKeys, policy.BlockedGenres = v.MaxContentRating, ex.Keys, ex.ExcludeGenres
				policy.Movie, policy.Show = ex.Movie, ex.Television
				if rule, ok := sink.CompilePluginListing(ctx, lib, q, policy); ok {
					return context.WithValue(ctx, pluginProjectedPredicateKey{}, projectedPredicateScope{lib.ID, rule})
				}
			}
		}
	}
	source, ok := s.d.PluginLibraries.(interface {
		ProjectedBrowsePredicate(context.Context, core.Library, frontend.ItemQuery, *libraryfilter.Filter, time.Time, time.Time) (ProjectedPluginPredicate, bool)
	})
	if !ok || !IndexedPluginLibraryBrowse(lib, q) || s.d.FlatPluginBrowseRules == nil || s.d.PageExclusions == nil {
		return ctx
	}
	policy, oldest, upcoming, ok := s.d.FlatPluginBrowseRules(v)
	if !ok {
		return ctx
	}
	rule, ok := source.ProjectedBrowsePredicate(ctx, lib, q, policy, oldest, upcoming)
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, pluginProjectedPredicateKey{}, projectedPredicateScope{lib.ID, rule})
}

type skipProjectedCountKey struct{}

func (s *Service) projectedCountKey(ctx context.Context, v *core.User, lib core.Library, q frontend.ItemQuery) string {
	if v == nil || !IndexedPluginLibraryBrowse(lib, q) || q.NoTotal || q.PluginScanLimit > 0 ||
		ctx.Value(skipProjectedCountKey{}) != nil ||
		s.d.PluginBrowsePolicyEpoch == nil {
		return ""
	}
	r, ok := s.d.PluginLibraries.(PluginCatalogRevision)
	if !ok {
		return ""
	}
	data, ok := r.CatalogRevision(ctx)
	if !ok {
		return ""
	}
	policy, err := s.d.PluginBrowsePolicyEpoch(ctx, v, lib.ID)
	if err != nil || policy == "" {
		return ""
	}
	var rules int64
	if s.d.ViewerRules != nil {
		rules, _ = s.d.ViewerRules(v)
	}
	var hidden []core.RatingKey
	if s.d.HiddenRecordingCopies != nil {
		hidden, err = s.d.HiddenRecordingCopies(ctx, v.ID)
		if err != nil {
			return ""
		}
		hidden = slices.Clone(hidden)
		slices.Sort(hidden)
	}
	q.Sort, q.Desc, q.Offset, q.Limit, q.IndexedOnly = "", false, 0, 0, false
	shape, err := json.Marshal(q)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d:%d:%s:%s:%v:%s", lib.ID, v.ID, data, rules, policy, v.MaxContentRating, hidden, shape)
}

// Service snapshots share the cache and its lock.
type pluginCountCache struct {
	mu      sync.Mutex
	totals  map[string]int
	pending map[string]chan struct{}
}

// projectedCount shares a cold count between concurrent requests for the
// same visibility and catalogue snapshot identity.
func (c *pluginCountCache) projectedCount(ctx context.Context, key string) (int, bool, func(int, bool), error) {
	if c == nil || key == "" {
		return 0, false, nil, nil
	}
	for {
		c.mu.Lock()
		if total, ok := c.totals[key]; ok {
			c.mu.Unlock()
			return total, true, nil, nil
		}
		if pending := c.pending[key]; pending != nil {
			c.mu.Unlock()
			select {
			case <-pending:
				continue
			case <-ctx.Done():
				return 0, false, nil, ctx.Err()
			}
		}
		pending := make(chan struct{})
		if c.pending == nil {
			c.pending = make(map[string]chan struct{})
		}
		c.pending[key] = pending
		c.mu.Unlock()
		return 0, false, func(total int, exact bool) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if exact {
				if len(c.totals) >= 1024 {
					clear(c.totals)
				}
				if c.totals == nil {
					c.totals = make(map[string]int)
				}
				c.totals[key] = total
			}
			delete(c.pending, key)
			close(pending)
		}, nil
	}
}
