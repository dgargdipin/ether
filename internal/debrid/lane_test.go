package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// laneCase is one combination of the context markers callers set today.
type laneCase struct {
	name     string
	ctx      context.Context
	checks   *int // next-episode session checks made
	detached bool
	src      context.Context // the context a detached reader was opened from
}

// laneStream is a cached on-demand stream a warm-up may be granted.
var laneStream = core.Release{ID: "stream-1", StreamOnDemand: true, StreamURL: "https://addon.example/s", Protocol: core.ProtocolHTTP,
	DebridCached: []string{"realdebrid"}}

func nopLaneBudget(context.Context, string, string, int64) error { return nil }

// laneMatrix builds every combination of the markers the lane reads, with
// the real setters, and each one again as a detached reader would see it.
func laneMatrix() []laneCase {
	purposes := []string{"", core.IndexerPurposeFeed, core.IndexerPurposeAvailability, core.IndexerPurposePlayback,
		core.IndexerPurposeDetail, core.IndexerPurposeWarmup, core.IndexerPurposeRescue, core.IndexerPurposeCaps,
		core.IndexerPurposeTest, core.IndexerPurposeConsole, core.IndexerPurposeOther}
	var out []laneCase
	for _, purpose := range purposes {
		for budget := range 3 { // none, approve-all hook, quota
			for analysis := range 3 { // none, core marker, debrid analysis read
				for next := range 4 { // none, no session check, not playing, playing
					for _, unattended := range []bool{false, true} {
						for spec := range 3 { // none, warm-up, promoted warm-up
							for _, explicit := range []bool{false, true} {
								for health := range 6 { // release check: no, yes; file check streams: off, on (x2)
									streams := health >> 1 // none, off, on
									if streams == 2 && (spec != 1 || purpose != core.IndexerPurposeWarmup) {
										// Only the client's file check sets this, on its speculative warm-up;
										// streams-off is also set by channel failover (channel_ready.go:205).
										continue
									}
									checks := new(int)
									ctx := context.Background()
									var name []string
									if explicit {
										ctx, name = core.WithExplicitPlay(ctx), append(name, "explicit")
									}
									if purpose != "" {
										ctx, name = core.WithIndexerPurpose(ctx, purpose), append(name, purpose)
									}
									if spec > 0 {
										var promote func()
										ctx, promote = core.WithSpeculative(ctx)
										name = append(name, "warm")
										if spec == 2 {
											promote()
											name[len(name)-1] = "promoted"
										}
									}
									if unattended {
										ctx, name = core.WithUnattendedSearch(ctx), append(name, "unattended")
									}
									if next > 0 {
										var playing func() bool
										if next > 1 {
											live := next == 3
											playing = func() bool { *checks++; return live }
										}
										ctx, name = core.WithNextEpisodePreparation(ctx, 9, playing), append(name, fmt.Sprintf("next%d", next))
									}
									switch budget {
									case 1:
										ctx, name = core.WithBackgroundBudget(ctx, nopLaneBudget), append(name, "budget")
									case 2:
										ctx, name = core.WithQuotaBudget(ctx, nopLaneBudget), append(name, "quota")
									}
									switch analysis {
									case 1:
										ctx, name = core.WithBackgroundAnalysis(ctx), append(name, "analysis")
									case 2:
										ctx, name = context.WithValue(ctx, analysisReadKey{}, true), append(name, "analysis-read")
									}
									if health&1 != 0 {
										ctx, name = core.WithReleaseHealthCheck(ctx), append(name, "health")
									}
									switch streams {
									case 1:
										ctx, name = core.WithoutOnDemandStreams(ctx), append(name, "streams-off")
									case 2:
										ctx, name = core.WithOnDemandStreamsForAvailability(ctx), append(name, "streams-on")
									}
									n := strings.Join(name, "+")
									out = append(out,
										laneCase{name: n, ctx: ctx, checks: checks, src: ctx},
										laneCase{name: n + " (detached)", ctx: inheritReadPriority(context.Background(), ctx), checks: checks, detached: true, src: ctx})
									if spec == 1 && health == 0 {
										// A warm-up granted its one on-demand stream (OnDemandAllowedAt at resolve).
										granted := core.WithOnDemandWarm(ctx, nil)
										core.OnDemandAllowedAt(granted, laneStream, 0)
										out = append(out, laneCase{name: n + "+granted", ctx: granted, checks: checks, src: granted})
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

// accountCheck is one site's decision: today's value from the same
// expression the site evaluates, and the Read the site reports.
type accountCheck struct {
	// reader marks a check a detached media reader can reach (a refresh or
	// reacquisition); only those are run on detached contexts.
	reader bool
	sites  string
	a      lane.Action
	class  lane.Class
	today  func(context.Context) (lane.Cell, lane.Read)
}

func boolToday(pred func(context.Context) bool) func(context.Context) (lane.Cell, lane.Read) {
	return func(ctx context.Context) (lane.Cell, lane.Read) { return lane.Bool(pred(ctx)), laneOf(ctx) }
}

func addToday(ctx context.Context) (lane.Cell, lane.Read) {
	allowed, live, asked := trialAdd(ctx)
	return lane.Bool(allowed), laneOf(ctx).WithLive(live, asked)
}

func accountChecks() []accountCheck {
	var out []accountCheck
	for _, c := range []lane.Class{lane.AddOnly, lane.CacheChecked, lane.NoItem, lane.StreamProvision, lane.PluginProvider} {
		out = append(out, accountCheck{true, "call.add paced.add acquire.add acquire.readd ad.acquire rd.findother", lane.Add, c, addToday})
	}
	return append(out,
		accountCheck{true, "rd.find rd.findsince", lane.ListRead, lane.AddOnly, func(ctx context.Context) (lane.Cell, lane.Read) {
			if !lowPriority(ctx) {
				return lane.Yes, laneOf(ctx)
			}
			return addToday(ctx)
		}},
		accountCheck{true, "ad.find", lane.ListRead, lane.AddOnly, boolToday(func(ctx context.Context) bool { return !lowPriority(ctx) })},
		accountCheck{true, "find.background", lane.SharedListRead, lane.CacheChecked, boolToday(core.IsBackgroundCheck)},
		accountCheck{true, "queue acquire.cachedonly", lane.Download, lane.CacheChecked, boolToday(func(ctx context.Context) bool { return !core.IsBackgroundCheck(ctx) })},
		accountCheck{true, "entry.acquire reserve remembered", lane.Wait, lane.AddOnly, func(ctx context.Context) (lane.Cell, lane.Read) {
			if lowPriority(ctx) {
				return lane.Yields, laneOf(ctx)
			}
			return lane.Waits, laneOf(ctx)
		}},
		accountCheck{true, "ondemand.renew", lane.OnDemand, lane.PluginProvider, boolToday(core.OnDemandStreamsAllowed)},
		accountCheck{true, "ondemand.open", lane.OnDemand, lane.PluginProvider, func(ctx context.Context) (lane.Cell, lane.Read) {
			allowed, r := onDemandOpen(ctx, laneStream)
			return lane.Bool(allowed), r
		}},
		accountCheck{false, "listwarm", lane.ListWarm, lane.CacheChecked, boolToday(func(ctx context.Context) bool {
			p := core.IndexerPurpose(ctx)
			return !core.IsUnattendedSearch(ctx) && (p == core.IndexerPurposeDetail || p == core.IndexerPurposePlayback)
		})},
		accountCheck{false, "seasonpack", lane.SeasonPacks, lane.CacheChecked, boolToday(func(ctx context.Context) bool { return !core.SpeculativeIndexerWork(ctx) })},
		accountCheck{false, "hints.play", lane.PlayHints, lane.PluginProvider, boolToday(explicitPlay)},
		accountCheck{false, "hints.search", lane.SearchHints, lane.PluginProvider, func(ctx context.Context) (lane.Cell, lane.Read) {
			return lane.Bool(searchHintsAllowed(ctx)), searchHintsRead(ctx)
		}},
	)
}

// knownDifference is a place the table decides differently from today's
// account-gate checks, with the reason. The shadow log on a real server
// shows these; anything not on this list fails the test.
type knownDifference struct {
	name, reason string
	applies      func(a lane.Action, c lane.Class, r lane.Read, today lane.Cell, detached bool) bool
}

func actionIn(a lane.Action, in ...lane.Action) bool {
	for _, x := range in {
		if a == x {
			return true
		}
	}
	return false
}

// accountKnownDifferences: kind (a) is the maintainer's ruling; kind (b)
// two of today's checks disagree for the same context, which one lane
// computed once shows; kind (c) a detached reader. Each reason names the
// pair of checks.
var accountKnownDifferences = []knownDifference{
	{"(a) rule 3: ask add on add-only providers",
		"mayTrialAdd (pacing.go) lets a console search, release check or Test add on Real-Debrid, AllDebrid and " +
			"Debrid-Link; rule 3 allows no add outside Play there except \"Add now\" (not built). Question 3.",
		func(a lane.Action, c lane.Class, r lane.Read, _ lane.Cell, _ bool) bool {
			return a == lane.Add && c == lane.AddOnly && r.Lane == lane.Ask
		}},
	{"(c) detached readers lose the opener's priority",
		"inheritReadPriority (engine.go) and httpSource.ReadAt carry mayTrialAdd and callerUrgent of the " +
			"opener, but lowPriority, IsBackgroundCheck and OnDemandStreamsAllowed read the reader's own empty " +
			"context: a warm-up's link refresh or reacquisition waits, reads and renews as Play while its add is " +
			"refused as background, and a failover's WithoutOnDemandStreams does not reach its renewals. The carried lane equals the opener's (asserted above).",
		func(a lane.Action, _ lane.Class, r lane.Read, _ lane.Cell, detached bool) bool {
			return detached && ((r.Lane == lane.Prepare || r.Lane == lane.Background) &&
				actionIn(a, lane.Wait, lane.ListRead, lane.Download, lane.OnDemand, lane.SharedListRead) ||
				a == lane.OnDemand && r.Marks&lane.MarkNoStreams != 0)
		}},
	{"(b) download gate vs add gate",
		"QueueDownload and acquireOn's cached-only flag (service.go) refuse uncached " +
			"downloads for IsBackgroundCheck only; mayTrialAdd refuses the add underneath (debrid.call.add, debrid.acquire.add) " +
			"for every background caller and every preparation except a live one (the viewer is playing the " +
			"previous episode), so none of those starts a download today either.",
		func(a lane.Action, _ lane.Class, r lane.Read, today lane.Cell, _ bool) bool {
			return a == lane.Download && today == lane.Yes && r.Marks&lane.MarkBackgroundCheck == 0 &&
				(r.Lane == lane.Prepare || r.Lane == lane.Background)
		}},
	{"(b) next-episode probe: account gate vs purpose-keyed checks",
		"lowPriority (pacing.go) reads the next-episode marker; SpeculativeIndexerWork, the purpose tag, " +
			"explicitPlay and OnDemandStreamsAllowed do not. The Plex first-play probe for the queue successor " +
			"(purpose playback, not speculative) is preparation at the add gate, Play for list warming, hints, " +
			"season packs and on-demand streams. Question 2.",
		func(a lane.Action, _ lane.Class, r lane.Read, today lane.Cell, _ bool) bool {
			return r.Lane == lane.Prepare && r.Marks&lane.MarkNextEpisode != 0 && today == lane.Yes &&
				actionIn(a, lane.ListWarm, lane.PlayHints, lane.SearchHints, lane.SeasonPacks, lane.OnDemand)
		}},
	{"(b) look-only work: add gate vs purpose-keyed checks",
		"mayTrialAdd refuses background checks and analysis reads; the purpose tag, SpeculativeIndexerWork and " +
			"explicitPlay (cache_hints.go, which misses the debrid analysis read) still let Play's look-only " +
			"probes and analysis warm lists, ask hints, search season packs or open on-demand streams.",
		func(a lane.Action, _ lane.Class, r lane.Read, today lane.Cell, _ bool) bool {
			return r.Lane == lane.Background && today == lane.Yes && r.Marks&(lane.MarkBackgroundCheck|lane.MarkAnalysis) != 0 &&
				actionIn(a, lane.ListWarm, lane.PlayHints, lane.SearchHints, lane.SeasonPacks, lane.OnDemand)
		}},
}

// unproduced names marker combinations no caller sets today. The matrix
// skips them: the lane order (FromMarks) decides them, not a site.
func unproduced(r lane.Read) string {
	switch {
	case r.Purpose == lane.PurposeFeed:
		// Only newznab's Manager.Recent sets the feed tag, on its own indexer
		// calls; the releases reach debrid later on their caller's context.
		return "feed tag at a debrid account"
	case r.Marks&lane.MarkNextEpisode != 0 && (r.Purpose == lane.PurposeFeed || r.Purpose == lane.PurposeAvailability):
		// Next-episode probes are tagged playback or warm-up (preresolve.go, prefetch.go);
		// feed polls and availability checks never carry the next-episode marker.
		return "next-episode preparation tagged feed or availability"
	case r.Marks&lane.MarkExplicitPlay != 0 && (r.Purpose == lane.PurposeConsole || r.Purpose == lane.PurposeTest || r.Marks&lane.MarkHealthCheck != 0):
		// The explicit Play mark is set only by Play start paths (broker, failover,
		// Plex); console searches, release checks and Test buttons never run inside one.
		return "explicit Play mark under an owner's console, Test or release check"
	}
	return ""
}

func TestAccountGateAgreesWithTable(t *testing.T) {
	hits := map[string]int{}
	unexplained := map[string][]string{}
	for _, tc := range laneMatrix() {
		src := laneOf(tc.src)
		if tc.detached && laneOf(tc.ctx) != src {
			t.Fatalf("%s: a detached reader reads lane %+v, its opener %+v", tc.name, laneOf(tc.ctx), src)
		}
		if unproduced(src) != "" {
			continue
		}
		for _, check := range accountChecks() {
			if tc.detached && !check.reader {
				continue
			}
			before := *tc.checks
			today, r := check.today(tc.ctx)
			if *tc.checks-before > 1 {
				t.Fatalf("%s %s: the session check ran %d times", tc.name, check.sites, *tc.checks-before)
			}
			table := lane.Decide(r, check.a, check.class)
			if table == today {
				continue
			}
			explained := false
			for _, k := range accountKnownDifferences {
				if k.applies(check.a, check.class, r, today, tc.detached) {
					hits[k.name]++
					explained = true
					break
				}
			}
			if !explained {
				key := fmt.Sprintf("%s/%s lane=%s today=%s table=%s", check.a, check.class, r.Lane, today, table)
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
	warm, _ := core.WithSpeculative(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeWarmup))
	granted := core.WithOnDemandWarm(warm, nil)
	if !core.OnDemandAllowedAt(granted, laneStream, 0) {
		t.Fatal("the matrix's warm-up was not granted its stream")
	}
	if allowed, r := onDemandOpen(granted, laneStream); !allowed || !r.Granted || lane.Decide(r, lane.OnDemand, lane.PluginProvider) != lane.Yes {
		t.Fatalf("granted warm open: allowed=%v read=%+v", allowed, r)
	}
	for _, k := range accountKnownDifferences {
		if hits[k.name] == 0 {
			t.Errorf("known difference %q no longer occurs: remove it", k.name)
		}
	}
}

// TestNoBackgroundAddRequest sends an add on every provider class under
// every background marker: no request leaves.
func TestNoBackgroundAddRequest(t *testing.T) {
	var requests int
	client := &http.Client{Transport: accountRequestFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	base := context.Background()
	warm, _ := core.WithSpeculative(base)
	for name, ctx := range map[string]context.Context{
		"background check":        core.WithBackgroundBudget(core.WithExplicitPlay(base), nopLaneBudget),
		"availability":            core.WithQuotaBudget(core.WithIndexerPurpose(base, core.IndexerPurposeAvailability), nopLaneBudget),
		"background analysis":     core.WithBackgroundAnalysis(base),
		"analysis read":           context.WithValue(base, analysisReadKey{}, true),
		"unattended job":          core.WithUnattendedSearch(core.WithIndexerPurpose(base, core.IndexerPurposeWarmup)),
		"detached warm-up reader": inheritReadPriority(context.Background(), core.WithUnattendedSearch(warm)),
	} {
		if r := laneOf(ctx); r.Lane != lane.Background {
			t.Fatalf("%s: lane %s, want background", name, r.Lane)
		}
		for path, class := range map[string]lane.Class{
			"/torrents/addMagnet": lane.AddOnly, "/v4/magnet/upload": lane.AddOnly, "/seedbox/add": lane.AddOnly,
			"/torrents/selectFiles/1": lane.AddOnly, "/torrents/createtorrent": lane.CacheChecked, "/cloud": lane.CacheChecked,
			"/transfer/create": lane.NoItem, "/v1/streams": lane.StreamProvision,
		} {
			if addClass(path) != class {
				t.Fatalf("%s: class %s, want %s", path, addClass(path), class)
			}
			_, _, err := call(ctx, client, "http://debrid.invalid", apiRequest{method: http.MethodPost, path: path}, nil)
			if !errors.Is(err, core.ErrForegroundOnly) || requests != 0 {
				t.Fatalf("%s %s: %d requests, %v", name, path, requests, err)
			}
		}
		// Plugin providers are gated only where an acquisition starts.
		h := laneHarness(t)
		_, _ = h.svc.ListReleaseFiles(ctx, core.Release{Name: "Movie", Protocol: core.ProtocolTorrent, InfoHash: testHash})
		for id, p := range h.provs {
			if p.adds != 0 {
				t.Fatalf("%s: %s (%s) added %d torrents", name, id, h.svc.entryByID(id).laneClass(), p.adds)
			}
		}
	}
}

func laneHarness(t *testing.T) *harness {
	h := newHarness(t, 1<<20, "plugin:example", "torbox", "realdebrid")
	for _, p := range h.provs {
		p.cached[testHash] = true
	}
	return h
}

// TestNoBackgroundAddRequestControl shows the harness above can add: the
// same release under Play does.
func TestNoBackgroundAddRequestControl(t *testing.T) {
	h := laneHarness(t)
	if _, err := h.svc.ListReleaseFiles(core.WithExplicitPlay(t.Context()), core.Release{Name: "Movie", Protocol: core.ProtocolTorrent, InfoHash: testHash}); err != nil {
		t.Fatal(err)
	}
	adds := 0
	for _, p := range h.provs {
		adds += p.adds
	}
	if adds == 0 {
		t.Fatal("Play added nothing: the background test proves nothing")
	}
}
