package debrid

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// laneOf is the caller's lane at the account gate: lane.Of with a debrid
// analysis read counted as analysis and, on a detached reader, the lane of
// the request that opened the source. It never calls the next-episode
// session check.
func laneOf(ctx context.Context) lane.Read {
	if src, ok := ctx.Value(inheritedAddPermissionKey{}).(context.Context); ok {
		return laneOf(src)
	}
	r := lane.Of(ctx)
	if isAnalysisRead(ctx) {
		r = lane.FromMarks(r.Marks|lane.MarkAnalysis, r.Purpose)
	}
	if t := keepTicketOf(ctx); t != nil {
		m := r.Marks | lane.MarkKeepAdmitted
		if t.purpose == KeepPurposeRestore {
			m |= lane.MarkKeepRestore
		}
		r = lane.FromMarks(m, r.Purpose)
	}
	return r
}

func explicitPlayLane(ctx context.Context) bool {
	r := laneOf(ctx)
	return r.Lane == lane.Play && r.Marks&lane.MarkExplicitPlay != 0
}

// addAllowed is mayTrialAdd at an add site, reported to the lane shadow.
func addAllowed(ctx context.Context, site lane.Site, c lane.Class) bool {
	if core.KeepWork(ctx) && core.KeepAdd(ctx) {
		// A Keep add: only through AcquireForKeep, its class switched on.
		r := laneOf(ctx)
		cell := keepAddGate(ctx, &r, c)
		lane.Shadow(site, r, lane.Add, c, cell)
		return cell == lane.Yes
	}
	allowed, live, asked := trialAdd(ctx)
	if PlayCacheOnly(ctx) {
		allowed = allowed && c == lane.CacheChecked && ctx.Value(atomicPlayCacheKey{}) != nil && ctx.Err() == nil
	}
	lane.Shadow(site, laneOf(ctx).WithLive(live, asked), lane.Add, c, lane.Bool(allowed))
	return allowed
}

// listReadAllowed is mayTrialAdd where it lets a low-priority caller read
// the Real-Debrid account list, reported to the lane shadow.
func listReadAllowed(ctx context.Context, site lane.Site) bool {
	allowed, live, asked := trialAdd(ctx)
	lane.Shadow(site, laneOf(ctx).WithLive(live, asked), lane.ListRead, lane.AddOnly, lane.Bool(allowed))
	return allowed
}

// fullListRead is true when the request is foreground or has trial-add permission.
func fullListRead(ctx context.Context, site lane.Site) bool {
	if !lowPriority(ctx) {
		lane.Shadow(site, laneOf(ctx), lane.ListRead, lane.AddOnly, lane.Yes)
		return true
	}
	return listReadAllowed(ctx, site)
}

// yields is yieldsToPlay at a site that decides whether a caller waits.
func yields(ctx context.Context, site lane.Site, c lane.Class) bool {
	low := yieldsToPlay(ctx)
	shadowWait(site, laneOf(ctx), c, low)
	return low
}

func shadowWait(site lane.Site, r lane.Read, c lane.Class, low bool) {
	today := lane.Waits
	if low {
		today = lane.Yields
	}
	lane.Shadow(site, r, lane.Wait, c, today)
}

// shadowed reports a yes/no answer a site already computed and returns it.
func shadowed(ctx context.Context, site lane.Site, a lane.Action, c lane.Class, today bool) bool {
	lane.Shadow(site, laneOf(ctx), a, c, lane.Bool(today))
	return today
}

// kindClass is a provider kind's class in the lane table.
func kindClass(kind string) lane.Class {
	switch kind {
	case config.DebridRealDebrid, config.DebridAllDebrid, config.DebridDebridLink:
		return lane.AddOnly
	case config.DebridTorBox, config.DebridTorrin, config.DebridOffcloud:
		return lane.CacheChecked
	case config.DebridPremiumize, config.DebridEasyDebrid, config.DebridDebrider:
		return lane.NoItem
	case config.DebridDebridge:
		return lane.StreamProvision
	}
	if strings.HasPrefix(kind, "plugin:") {
		return lane.PluginProvider
	}
	return lane.AddOnly
}

func (e *entry) laneClass() lane.Class { return kindClass(e.config().Kind) }

// addClass is the class of the provider behind an add endpoint call()
// gates. Each provider has its own add path.
func addClass(path string) lane.Class {
	switch path {
	case "/torrents/createtorrent", torrinJobsPath, torrinUploadPath, "/cloud":
		return lane.CacheChecked
	case "/transfer/create":
		return lane.NoItem
	case "/v1/streams":
		return lane.StreamProvision
	}
	return lane.AddOnly
}

// onDemandAllowed is the on-demand stream check at open: allowed for Play,
// or the one stream a warm-up was granted (read only when needed, as it
// spends the grant).
func onDemandAllowed(ctx context.Context, rel core.Release) bool {
	allowed, r := onDemandOpen(ctx, rel)
	lane.Shadow(lane.SiteOnDemandOpen, r, lane.OnDemand, lane.PluginProvider, lane.Bool(allowed))
	return allowed
}

// onDemandOpen reads the lane before today's check (as grabPermitted in
// newznab does), so a promotion between the two shows as a difference
// without the promoted mark.
func onDemandOpen(ctx context.Context, rel core.Release) (bool, lane.Read) {
	r := laneOf(ctx)
	allowed := core.OnDemandStreamsAllowed(ctx)
	if !allowed {
		allowed = core.OnDemandWarmGranted(ctx, rel)
		r.Granted = allowed
	}
	return allowed, r
}

// searchHintsRead is the search-time cache-hint gate's view of the request.
func searchHintsRead(ctx context.Context) lane.Read {
	r := laneOf(ctx)
	r.CachedOnly = core.CachedIndexerSearch(ctx) || isAnalysisRead(ctx)
	return r
}

func searchHintsAllowed(ctx context.Context) bool {
	r := searchHintsRead(ctx)
	decision := lane.Decide(r, lane.SearchHints, lane.PluginProvider)
	lane.Shadow(lane.SiteHintsSearch, r, lane.SearchHints, lane.PluginProvider, decision)
	return decision == lane.Yes
}
