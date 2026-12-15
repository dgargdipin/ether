package newznab

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

type indexerLaneCase struct {
	name string
	ctx  context.Context
	caps bool // inside a caps fetch
}

func nopIndexerBudget(context.Context, string, string, int64) error { return nil }

// indexerLaneMatrix builds every combination of the markers the lane
// reads with the real setters, each again inside a caps fetch.
func indexerLaneMatrix() []indexerLaneCase {
	purposes := []string{"", core.IndexerPurposeFeed, core.IndexerPurposeAvailability, core.IndexerPurposePlayback,
		core.IndexerPurposeDetail, core.IndexerPurposeWarmup, core.IndexerPurposeRescue, core.IndexerPurposeCaps,
		core.IndexerPurposeTest, core.IndexerPurposeConsole, core.IndexerPurposeOther}
	var out []indexerLaneCase
	for _, purpose := range purposes {
		for budget := range 3 {
			for _, analysis := range []bool{false, true} {
				for _, next := range []bool{false, true} {
					for _, unattended := range []bool{false, true} {
						for spec := range 3 {
							for _, explicit := range []bool{false, true} {
								for _, grabs := range []bool{false, true} {
									for _, cached := range []bool{false, true} {
										ctx := context.Background()
										var name []string
										add := func(c context.Context, n string) { ctx, name = c, append(name, n) }
										if explicit {
											add(core.WithExplicitPlay(ctx), "explicit")
										}
										if purpose != "" {
											add(core.WithIndexerPurpose(ctx, purpose), purpose)
										}
										if spec > 0 {
											c, promote := core.WithSpeculative(ctx)
											add(c, "warm")
											if spec == 2 {
												promote()
												name[len(name)-1] = "promoted"
											}
										}
										if unattended {
											add(core.WithUnattendedSearch(ctx), "unattended")
										}
										if next {
											add(core.WithNextEpisodePreparation(ctx, 9, nil), "next")
										}
										switch budget {
										case 1:
											add(core.WithBackgroundBudget(ctx, nopIndexerBudget), "budget")
										case 2:
											add(core.WithQuotaBudget(ctx, nopIndexerBudget), "quota")
										}
										if analysis {
											add(core.WithBackgroundAnalysis(ctx), "analysis")
										}
										if grabs {
											add(core.WithSpeculativeGrabs(ctx), "grabs")
										}
										if cached {
											add(core.WithCachedIndexerSearch(ctx), "cached")
										}
										n := strings.Join(name, "+")
										out = append(out, indexerLaneCase{name: n, ctx: ctx},
											indexerLaneCase{name: n + " (caps)", ctx: capsPurpose(ctx), caps: true})
									}
								}
							}
						}
					}
				}
			}
		}
	}
	return out
}

type indexerCheck struct {
	sites string
	a     lane.Action
	// caps marks a check a caps fetch reaches with its re-tagged context.
	caps  bool
	today func(context.Context) (lane.Cell, lane.Read)
}

func indexerBool(pred func(context.Context) bool) func(context.Context) (lane.Cell, lane.Read) {
	return func(ctx context.Context) (lane.Cell, lane.Read) { return lane.Bool(pred(ctx)), indexerLane(ctx) }
}

func indexerChecks() []indexerCheck {
	share := func(kind string) func(context.Context) (lane.Cell, lane.Read) {
		return func(ctx context.Context) (lane.Cell, lane.Read) {
			return shareCell(usagePurpose(ctx), kind), indexerLane(ctx)
		}
	}
	return []indexerCheck{
		{"newznab.share (hit)", lane.Share, true, share("hit")},
		{"newznab.share (grab)", lane.GrabShare, false, share("grab")},
		{"newznab.ceiling", lane.Ceiling, true, indexerBool(func(ctx context.Context) bool {
			background := backgroundSearch(ctx)
			if _, was, caps := capsRequest(ctx); caps {
				background = was
			}
			return background
		})},
		{"newznab.pace", lane.Pace, true, func(ctx context.Context) (lane.Cell, lane.Read) {
			if backgroundSearch(ctx) {
				return lane.Yields, paceLane(ctx)
			}
			return lane.Waits, paceLane(ctx)
		}},
		{"newznab.cacheonly", lane.LiveSearch, false, func(ctx context.Context) (lane.Cell, lane.Read) {
			cacheOnly := core.CachedIndexerSearch(ctx)
			r := indexerLane(ctx)
			r.CachedOnly = cacheOnly
			return lane.Bool(!cacheOnly), r
		}},
		{"newznab.rescue", lane.Rescue, false, func(ctx context.Context) (lane.Cell, lane.Read) {
			r := paceLane(ctx)
			r.CachedOnly = core.CachedIndexerSearch(ctx)
			return lane.Bool(rescueAllowed(ctx, lane.SiteRescueClient)), r
		}},
		{"newznab.grab", lane.Grab, false, func(ctx context.Context) (lane.Cell, lane.Read) {
			r := indexerLane(ctx)
			allowed := !backgroundSearch(ctx)
			if !allowed {
				r.Granted = core.SpeculativeGrabsAllowed(ctx)
				allowed = r.Granted
			}
			return lane.Bool(allowed), r
		}},
		// cardigann/search.go burstAllowed.
		{"cardigann.burst", lane.Burst, false, func(ctx context.Context) (lane.Cell, lane.Read) {
			return lane.Bool(!core.IsUnattendedSearch(ctx) && !core.IsBackgroundCheck(ctx)), lane.Of(ctx)
		}},
	}
}

type indexerKnownDifference struct {
	name, reason string
	applies      func(a lane.Action, r lane.Read, today lane.Cell, caps bool) bool
}

// indexerKnownDifferences: kind (b) two of today's checks disagree for the
// same context; kind (c) a carried lane (caps fetch). Each reason names
// the pair of checks.
var indexerKnownDifferences = []indexerKnownDifference{
	{"(b) next-episode probe: account gate vs indexer gate",
		"lowPriority (debrid/pacing.go) reads the next-episode marker, backgroundSearch (breaker.go), " +
			"SpeculativeIndexerWork and the burst check do not: the Plex first-play probe for the queue successor " +
			"(purpose playback, not speculative) is preparation at the account gate and Play at the indexers " +
			"(no ceiling, rescue, grabs, bursts; the pacer reads paceLane, which leaves the mark out). Question 2.",
		func(a lane.Action, r lane.Read, today lane.Cell, _ bool) bool {
			return r.Lane == lane.Prepare && r.Marks&lane.MarkNextEpisode != 0 && r.Marks&(lane.MarkSpeculative|lane.MarkUnattended) == 0 &&
				(a == lane.Ceiling || a == lane.Grab || a == lane.Burst)
		}},
	{"(b) burst gate vs backgroundSearch",
		"The fallback burst gate does not read analysis, feed and availability marks.",
		func(a lane.Action, r lane.Read, today lane.Cell, _ bool) bool {
			return r.Lane == lane.Background && today == lane.Yes && a == lane.Burst
		}},
	{"(c) caps fetch is re-tagged and spends no share",
		"capsPurpose (usage.go) re-tags a caps fetch caps, so speculativeRoom (api_limits.go) holds it " +
			"to no speculative share; the carried lane keeps the caller's purpose and asks for the caller's share.",
		func(a lane.Action, r lane.Read, today lane.Cell, caps bool) bool {
			return caps && a == lane.Share && today == lane.ShareNone
		}},
}

// indexerUnproduced names marker combinations no caller sets today.
func indexerUnproduced(r lane.Read) string {
	return ""
}

func TestIndexerBudgetsAgreeWithTable(t *testing.T) {
	hits := map[string]int{}
	unexplained := map[string][]string{}
	for _, tc := range indexerLaneMatrix() {
		if indexerUnproduced(lane.Of(tc.ctx)) != "" {
			continue
		}
		for _, check := range indexerChecks() {
			if tc.caps && !check.caps {
				continue
			}
			today, r := check.today(tc.ctx)
			table := lane.Decide(r, check.a, lane.Indexer)
			if table == today {
				continue
			}
			explained := false
			for _, k := range indexerKnownDifferences {
				if k.applies(check.a, r, today, tc.caps) {
					hits[k.name]++
					explained = true
					break
				}
			}
			if !explained {
				key := fmt.Sprintf("%s lane=%s today=%s table=%s", check.sites, r.Lane, today, table)
				unexplained[key] = append(unexplained[key], tc.name)
			}
		}
	}
	keys := make([]string, 0, len(unexplained))
	for k := range unexplained {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ex := unexplained[k]
		t.Errorf("unexplained difference %s (%d cases), e.g. %s", k, len(ex), strings.Join(ex[:min(4, len(ex))], ", "))
	}
	for _, k := range indexerKnownDifferences {
		if hits[k.name] == 0 {
			t.Errorf("known difference %q no longer occurs: remove it", k.name)
		}
	}
}
