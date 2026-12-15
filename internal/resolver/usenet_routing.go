package resolver

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type usenetRoutingKey struct{}

type usenetRouting struct {
	only, fallback, cooloff, preferLocal bool
	failedPreference, pinStatus          string
	first                                Trace
	completedAnimePool                   *[]core.Release
}

func usenetFirstConfigured(cfg config.Resolver) bool {
	return strings.EqualFold(strings.TrimSpace(cfg.SourcePreference), PreferUsenet)
}

func usenetOnlyConfigured(cfg config.Resolver) bool {
	return cfg.SourceAlwaysFirst && usenetFirstConfigured(cfg)
}

// pinSkippedByRoutingNote is the pin status shown when "Always Usenet" skips a
// pin that is not a Usenet release.
const pinSkippedByRoutingNote = "skipped: Always Usenet only uses Usenet"

// pinExcludedByRouting reports whether "Always Usenet" excludes rel, so an
// owner pin on it cannot apply. It matches allowsExplicit when only is set.
// Resolver and playback both read pins through pinForResolve, so they agree.
func pinExcludedByRouting(cfg config.Resolver, rel core.Release) bool {
	return usenetOnlyConfigured(cfg) && rel.Protocol != core.ProtocolUsenet
}

func (r *usenetRouting) allows(rel core.Release) bool {
	if r == nil {
		return true
	}
	inFirst := rel.Protocol == core.ProtocolUsenet || (r.preferLocal && rel.GrantedLocalFile())
	return inFirst != r.fallback
}

func (r *usenetRouting) allowsExplicit(rel core.Release) bool {
	if r == nil {
		return true
	}
	if r.only {
		return rel.Protocol == core.ProtocolUsenet
	}
	// Under "Usenet first", explicit owner pins and saved viewer version choices
	// run once on the first pass regardless of source, and are skipped on fallback.
	return !r.fallback
}

func (r *usenetRouting) retry(ctx context.Context, err error) bool {
	var pinErr *core.PinnedReleaseError
	return r != nil && !r.only && !r.fallback && !r.cooloff && err != nil && ctx.Err() == nil &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, core.ErrPreparing) &&
		!errors.Is(err, core.ErrForegroundOnly) && !errors.Is(err, core.ErrMoreCandidates) &&
		!errors.As(err, &pinErr)
}

func (s *Service) resolve(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, q config.Quality, dec profileDecision) (*core.Resolution, error) {
	cfg := s.resolverCfg()
	if !usenetFirstConfigured(cfg) || (!cfg.SourceAlwaysFirst && !core.IsAutoVersionSelector(req.Prefer) && req.Prefer != core.MoreVersionsSelector) {
		return s.resolvePass(ctx, req, profile, q, dec, nil)
	}
	// A complete Usenet pass can reuse the usual discovery, early validation
	// and optimistic play paths. The fallback pass can reuse the same search
	// cache, but only admits sources the first pass did not consider.
	route := &usenetRouting{only: cfg.SourceAlwaysFirst, preferLocal: core.IsAutoVersionSelector(req.Prefer)}
	res, err := s.resolvePass(ctx, req, profile, q, dec, route)
	if res != nil || !route.retry(ctx, err) {
		return res, err
	}
	fallback := *route
	fallback.fallback = true
	return s.resolvePass(ctx, req, profile, q, dec, &fallback)
}

func routedReleases(ctx context.Context, releases []core.Release) []core.Release {
	route, _ := ctx.Value(usenetRoutingKey{}).(*usenetRouting)
	if route == nil {
		return releases
	}
	return slices.DeleteFunc(slices.Clone(expandReleaseFallbacks(releases)), func(rel core.Release) bool {
		return !route.allows(rel)
	})
}
