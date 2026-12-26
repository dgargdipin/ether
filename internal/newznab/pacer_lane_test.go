package newznab

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// The tests in this file pin down the pacer class each kind of request
// gets, by the requests the indexer actually receives: their order, their
// departure times on the fake clock and their purpose labels, and the
// refusals and retry hints of requests that are not sent. A request sent
// alone departs at the same time in any class, so each scenario queues
// reference waiters of fixed classes on the host's pacer around the
// request under test; its class decides where it lands among them.

var paceClassNames = [paceClasses]string{"foreground", "grab", "search"}

type paceScenario struct {
	name string
	// ctx builds the request's context; between, when set, runs once the
	// request and the late waiters are queued.
	ctx  func(context.Context) (ctx context.Context, between func())
	call string // "search", "request", "grab" or "caps"
	// refs are queued before the request under test, late after it.
	refs, late []paceClass
	fresh      bool // the search asks for fresh results
	cold       bool // caps not fetched yet: the request fetches them
	missing    bool // the indexer answers caps 404 at /api, so caps fall back to /api/newznab
	quota      bool // a learned quota is spent before the request
}

// runPaceScenario runs sc on a fresh client whose indexer allows one
// request a second and returns the trace: one line per request the
// indexer received, waiter granted or refused, and result, with its
// offset on the fake clock from the first departure.
func runPaceScenario(t *testing.T, sc paceScenario) []string {
	t.Helper()
	var (
		mu  sync.Mutex
		got []string
	)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		rec := func(format string, args ...any) {
			mu.Lock()
			got = append(got, fmt.Sprintf("+%s ", time.Since(start))+fmt.Sprintf(format, args...))
			mu.Unlock()
		}
		c := New(budgetIndexer(), nil, Options{Vault: &testVault{}})
		c.guarded.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			what := r.URL.Path
			if v := r.URL.Query().Get("t"); v != "" {
				what += " t=" + v
			}
			rec("sent %s purpose=%s", what, usagePurpose(r.Context()))
			switch {
			case r.URL.Query().Get("t") == "caps" && sc.missing && r.URL.Path == "/api":
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: http.NoBody}, nil
			case r.URL.Query().Get("t") == "caps":
				return budgetResponse(budgetCaps), nil
			case r.URL.Path == "/nzb":
				return budgetResponse(fakeNZB), nil
			}
			return budgetResponse(pacedResult), nil
		})
		p := c.hosts.pacer(hostKey(c.Config().URL))
		p.noteHeader(time.Second, paceQuietPeriod)
		play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		// The first departure is now, so everything after it queues.
		if sc.cold {
			if err := p.wait(play, paceForeground, 0); err != nil {
				t.Fatal(err)
			}
			rec("primer")
		} else if _, err := c.Caps(play); err != nil {
			t.Fatal(err)
		}
		if sc.quota {
			// One request an hour, with a burst of four: five departures
			// leave background work no turn for about an hour.
			p.noteQuotaHeader(time.Hour, 1)
			for range 5 {
				if err := p.wait(play, paceForeground, 0); err != nil {
					t.Fatal(err)
				}
				rec("primer")
			}
		}
		refCtx := core.WithBackgroundAnalysis(t.Context())
		var wg sync.WaitGroup
		queue := func(name string, refs []paceClass) {
			for i, cls := range refs {
				wg.Go(func() {
					err := p.wait(refCtx, cls, 0)
					rec("%s%d %s err=%v", name, i+1, paceClassNames[cls], err)
				})
				synctest.Wait()
			}
		}
		queue("ref", sc.refs)
		ctx, between := sc.ctx(t.Context())
		wg.Go(func() {
			var err error
			switch sc.call {
			case "request":
				_, err = pacedSearchRequest(ctx, c, 1)
			case "search":
				req := pacedReq(1)
				req.Fresh = sc.fresh
				_, err = c.Search(ctx, req)
			case "grab":
				_, err = c.FetchNZB(ctx, core.Release{ID: "dune-1", Name: "Dune.2021.1080p.WEB-DL.x264-GRP",
					NZBURL: "http://127.0.0.1:18001/nzb?id=dune-1"})
			case "caps":
				_, err = c.Caps(ctx)
			default:
				t.Errorf("unknown call %q", sc.call)
			}
			if hint, ok := PacedRetryAfter(err); ok {
				rec("refused retry=%s", hint)
				return
			}
			rec("done err=%v", err)
		})
		synctest.Wait()
		queue("late", sc.late)
		if between != nil {
			between()
		}
		wg.Wait()
	})
	return got
}

func paceCtx(mark func(context.Context) context.Context) func(context.Context) (context.Context, func()) {
	return func(ctx context.Context) (context.Context, func()) { return mark(ctx), nil }
}

func purposeCtx(purpose string) func(context.Context) (context.Context, func()) {
	return paceCtx(func(ctx context.Context) context.Context { return core.WithIndexerPurpose(ctx, purpose) })
}

func speculativeWarmup(ctx context.Context) (context.Context, func()) {
	return core.WithSpeculative(core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup))
}

var (
	// contended queues a grab and a search ahead of the request: a
	// foreground request departs first, a grab second, a search third.
	contended = []paceClass{paceGrab, paceSearch}
	// pastBound queues foreground work up to the background wait bound.
	pastBound = slices.Repeat([]paceClass{paceForeground}, int(maxBackgroundPaceWait/time.Second))
)

func paceScenarios() []paceScenario {
	return []paceScenario{
		{name: "background search", call: "request", refs: contended, ctx: paceCtx(core.WithBackgroundAnalysis)},
		{name: "permitted background grab", call: "grab", refs: contended, ctx: paceCtx(func(ctx context.Context) context.Context {
			return core.WithSpeculativeGrabs(core.WithBackgroundAnalysis(ctx))
		})},
		{name: "play search", call: "search", refs: contended, ctx: purposeCtx(core.IndexerPurposePlayback)},
		{name: "play grab", call: "grab", refs: contended, ctx: purposeCtx(core.IndexerPurposePlayback)},
		{name: "explicit play search", call: "search", refs: contended, ctx: paceCtx(core.WithExplicitPlay)},
		{name: "bare warm-up grab", call: "grab", refs: contended, ctx: purposeCtx(core.IndexerPurposeWarmup)},
		{name: "cold warm-up", call: "search", refs: contended, ctx: func(ctx context.Context) (context.Context, func()) {
			ctx, _ = speculativeWarmup(ctx)
			return ctx, nil
		}},
		{name: "speculative warm-up search", call: "request", refs: contended, ctx: func(ctx context.Context) (context.Context, func()) {
			ctx, _ = speculativeWarmup(ctx)
			return ctx, nil
		}},
		{name: "promoted warm-up search", call: "search", refs: contended, ctx: func(ctx context.Context) (context.Context, func()) {
			ctx, promote := speculativeWarmup(ctx)
			promote()
			return ctx, nil
		}},
		// The class is read once, when the request joins the queue. This
		// low-level request still needs Play to take over before reservation.
		{name: "warm-up search promoted while queued", call: "request", refs: contended, ctx: speculativeWarmup},
		{name: "next-episode probe", call: "search", refs: contended, ctx: paceCtx(func(ctx context.Context) context.Context {
			return core.WithNextEpisodePreparation(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), 9, nil)
		})},
		{name: "next-episode probe, untagged", call: "search", refs: contended, ctx: paceCtx(func(ctx context.Context) context.Context {
			return core.WithNextEpisodePreparation(ctx, 9, nil)
		})},
		{name: "next-episode speculative", call: "request", refs: contended, ctx: func(ctx context.Context) (context.Context, func()) {
			ctx, _ = speculativeWarmup(ctx)
			return core.WithNextEpisodePreparation(ctx, 9, nil), nil
		}},
		{name: "next-episode unattended", call: "request", refs: contended, ctx: paceCtx(func(ctx context.Context) context.Context {
			return core.WithNextEpisodePreparation(core.WithUnattendedSearch(ctx), 9, nil)
		})},
		{name: "attended detail", call: "search", fresh: true, refs: contended, ctx: purposeCtx(core.IndexerPurposeDetail)},
		// An unattended detail lookup may reuse caps, but cannot fetch them.
		{name: "unattended detail caps", call: "caps", cold: true, refs: contended, ctx: paceCtx(func(ctx context.Context) context.Context {
			return core.WithUnattendedSearch(core.WithIndexerPurpose(ctx, core.IndexerPurposeDetail))
		})},
		{name: "console search", call: "search", refs: contended, ctx: purposeCtx(core.IndexerPurposeConsole)},
		{name: "background search past the wait bound", call: "request", refs: pastBound, ctx: paceCtx(core.WithBackgroundAnalysis)},
		{name: "play search past the wait bound", call: "search", refs: pastBound, ctx: purposeCtx(core.IndexerPurposePlayback)},
		{name: "background search with the quota spent", call: "request", quota: true, ctx: paceCtx(core.WithBackgroundAnalysis)},
		{name: "play search with the quota spent", call: "search", quota: true, ctx: purposeCtx(core.IndexerPurposePlayback)},
		// fetchCaps takes its first turn on the caller's context and the
		// fallback GET another on the caps-tagged context. The late
		// searches are queued when the fallback joins.
		{name: "caps fallback for a detail caller", call: "caps", cold: true, missing: true, refs: contended,
			late: []paceClass{paceSearch, paceSearch}, ctx: purposeCtx(core.IndexerPurposeDetail)},
		{name: "caps fallback for a background caller", call: "caps", cold: true, missing: true, refs: contended,
			late: []paceClass{paceSearch, paceSearch}, ctx: paceCtx(core.WithBackgroundAnalysis)},
		{name: "caps fallback for an availability caller", call: "caps", cold: true, missing: true, refs: contended,
			late: []paceClass{paceSearch, paceSearch}, ctx: purposeCtx(core.IndexerPurposeAvailability)},
		{name: "caps fallback for a feed caller", call: "caps", cold: true, missing: true, refs: contended,
			late: []paceClass{paceSearch, paceSearch}, ctx: purposeCtx(core.IndexerPurposeFeed)},
		{name: "caps fallback for a play caller", call: "caps", cold: true, missing: true, refs: contended,
			late: []paceClass{paceSearch, paceSearch}, ctx: purposeCtx(core.IndexerPurposePlayback)},
	}
}

// paceTraces are the traces of paceScenarios, recorded on the pacer as it
// decides before the lane table: a request's class comes from
// backgroundSearch on the request's own context.
var paceTraces = map[string][]string{
	"background search": {
		"+0s sent /api t=caps purpose=caps",
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
		"+3s sent /api t=movie purpose=other",
		"+3s done err=<nil>",
	},
	"permitted background grab": {
		"+0s sent /api t=caps purpose=caps",
		"+1s ref1 grab err=<nil>",
		"+2s sent /nzb purpose=other",
		"+2s done err=<nil>",
		"+3s ref2 search err=<nil>",
	},
	"play search": {
		"+0s sent /api t=caps purpose=caps",
		"+1s sent /api t=movie purpose=playback",
		"+1s done err=<nil>",
		"+2s ref1 grab err=<nil>",
		"+3s ref2 search err=<nil>",
	},
	"play grab": {
		"+0s sent /api t=caps purpose=caps",
		"+1s sent /nzb purpose=playback",
		"+1s done err=<nil>",
		"+2s ref1 grab err=<nil>",
		"+3s ref2 search err=<nil>",
	},
	"explicit play search": {
		"+0s sent /api t=caps purpose=caps",
		"+1s sent /api t=movie purpose=other",
		"+1s done err=<nil>",
		"+2s ref1 grab err=<nil>",
		"+3s ref2 search err=<nil>",
	},
	"bare warm-up grab": {
		"+0s sent /api t=caps purpose=caps",
		"+0s done err=" + core.ErrForegroundOnly.Error(),
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
	},
	"cold warm-up": {
		"+0s sent /api t=caps purpose=caps",
		"+0s done err=" + core.ErrForegroundOnly.Error(),
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
	},
	"speculative warm-up search": {
		"+0s sent /api t=caps purpose=caps",
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
		"+3s done err=" + core.ErrForegroundOnly.Error(),
	},
	"promoted warm-up search": {
		"+0s sent /api t=caps purpose=caps",
		"+1s sent /api t=movie purpose=playback",
		"+1s done err=<nil>",
		"+2s ref1 grab err=<nil>",
		"+3s ref2 search err=<nil>",
	},
	"warm-up search promoted while queued": {
		"+0s sent /api t=caps purpose=caps",
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
		"+3s sent /api t=movie purpose=playback",
		"+3s done err=<nil>",
	},
	"next-episode probe": {
		"+0s sent /api t=caps purpose=caps",
		"+1s sent /api t=movie purpose=playback",
		"+1s done err=<nil>",
		"+2s ref1 grab err=<nil>",
		"+3s ref2 search err=<nil>",
	},
	"next-episode probe, untagged": {
		"+0s sent /api t=caps purpose=caps",
		"+1s sent /api t=movie purpose=other",
		"+1s done err=<nil>",
		"+2s ref1 grab err=<nil>",
		"+3s ref2 search err=<nil>",
	},
	"next-episode speculative": {
		"+0s sent /api t=caps purpose=caps",
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
		"+3s done err=" + core.ErrForegroundOnly.Error(),
	},
	"next-episode unattended": {
		"+0s sent /api t=caps purpose=caps",
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
		"+3s done err=" + core.ErrForegroundOnly.Error(),
	},
	"attended detail": {
		"+0s sent /api t=caps purpose=caps",
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
		"+3s sent /api t=movie purpose=detail",
		"+3s done err=<nil>",
	},
	"unattended detail caps": {
		"+0s primer",
		"+0s done err=" + core.ErrForegroundOnly.Error(),
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
	},
	"console search": {
		"+0s sent /api t=caps purpose=caps",
		"+1s sent /api t=movie purpose=console",
		"+1s done err=<nil>",
		"+2s ref1 grab err=<nil>",
		"+3s ref2 search err=<nil>",
	},
	"background search past the wait bound": {
		"+0s sent /api t=caps purpose=caps",
		"+0s refused retry=9s",
		"+1s ref1 foreground err=<nil>",
		"+2s ref2 foreground err=<nil>",
		"+3s ref3 foreground err=<nil>",
		"+4s ref4 foreground err=<nil>",
		"+5s ref5 foreground err=<nil>",
		"+6s ref6 foreground err=<nil>",
		"+7s ref7 foreground err=<nil>",
		"+8s ref8 foreground err=<nil>",
	},
	"play search past the wait bound": {
		"+0s sent /api t=caps purpose=caps",
		"+1s ref1 foreground err=<nil>",
		"+2s ref2 foreground err=<nil>",
		"+3s ref3 foreground err=<nil>",
		"+4s ref4 foreground err=<nil>",
		"+5s ref5 foreground err=<nil>",
		"+6s ref6 foreground err=<nil>",
		"+7s ref7 foreground err=<nil>",
		"+8s ref8 foreground err=<nil>",
		"+9s sent /api t=movie purpose=playback",
		"+9s done err=<nil>",
	},
	"background search with the quota spent": {
		"+0s sent /api t=caps purpose=caps",
		"+1s primer",
		"+2s primer",
		"+3s primer",
		"+4s primer",
		"+5s primer",
		"+5s refused retry=59m55s",
	},
	"play search with the quota spent": {
		"+0s sent /api t=caps purpose=caps",
		"+1s primer",
		"+2s primer",
		"+3s primer",
		"+4s primer",
		"+5s primer",
		"+6s sent /api t=movie purpose=playback",
		"+6s done err=<nil>",
	},
	"caps fallback for a detail caller": {
		"+0s primer",
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
		"+3s sent /api t=caps purpose=caps",
		"+4s sent /api/newznab t=caps purpose=caps",
		"+4s done err=<nil>",
		"+5s late1 search err=<nil>",
		"+6s late2 search err=<nil>",
	},
	"caps fallback for a background caller": {
		"+0s primer",
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
		"+3s sent /api t=caps purpose=caps",
		"+4s late1 search err=<nil>",
		"+5s late2 search err=<nil>",
		"+6s sent /api/newznab t=caps purpose=caps",
		"+6s done err=<nil>",
	},
	"caps fallback for an availability caller": {
		"+0s primer",
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
		"+3s sent /api t=caps purpose=caps",
		"+4s sent /api/newznab t=caps purpose=caps",
		"+4s done err=<nil>",
		"+5s late1 search err=<nil>",
		"+6s late2 search err=<nil>",
	},
	"caps fallback for a feed caller": {
		"+0s primer",
		"+1s ref1 grab err=<nil>",
		"+2s ref2 search err=<nil>",
		"+3s sent /api t=caps purpose=caps",
		"+4s sent /api/newznab t=caps purpose=caps",
		"+4s done err=<nil>",
		"+5s late1 search err=<nil>",
		"+6s late2 search err=<nil>",
	},
	"caps fallback for a play caller": {
		"+0s primer",
		"+1s sent /api t=caps purpose=caps",
		"+2s sent /api/newznab t=caps purpose=caps",
		"+2s done err=<nil>",
		"+3s ref1 grab err=<nil>",
		"+4s ref2 search err=<nil>",
		"+5s late1 search err=<nil>",
		"+6s late2 search err=<nil>",
	},
}

// TestPacerRequestTraces compares the requests the indexer receives in
// each scenario, with their departure times, with the recorded traces.
func TestPacerRequestTraces(t *testing.T) {
	scenarios := paceScenarios()
	if len(scenarios) != len(paceTraces) {
		t.Fatalf("%d scenarios, %d traces", len(scenarios), len(paceTraces))
	}
	for _, sc := range scenarios {
		want, ok := paceTraces[sc.name]
		if !ok {
			t.Errorf("%s: no recorded trace", sc.name)
			continue
		}
		if got := runPaceScenario(t, sc); !slices.Equal(got, want) {
			t.Errorf("%s: trace differs\ngot:\n\t%s\nwant:\n\t%s", sc.name, strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
		}
	}
}

// frozenPaceClass is paceClassFor as it decided before the lane table,
// with backgroundSearch (breaker.go) copied from the core markers it read.
func frozenPaceClass(ctx context.Context) paceClass {
	background := core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx) ||
		core.IsBackgroundAnalysis(ctx) || core.IndexerPurpose(ctx) == core.IndexerPurposeFeed
	if !background {
		return paceForeground
	}
	if grab, _ := ctx.Value(paceGrabKey{}).(bool); grab {
		return paceGrab
	}
	return paceSearch
}

// TestPaceClassForMatchesFrozenPredicate checks paceClassFor against the
// frozen predicate for every marker combination, each also inside a caps
// fetch, as a search and as a grab.
func TestPaceClassForMatchesFrozenPredicate(t *testing.T) {
	var seen [paceClasses]int
	for _, tc := range indexerLaneMatrix() {
		for _, grab := range []bool{false, true} {
			ctx, name := tc.ctx, tc.name
			if grab {
				ctx, name = withPaceGrab(ctx), name+" (grab)"
			}
			want := frozenPaceClass(ctx)
			seen[want]++
			if got := paceClassFor(ctx); got != want {
				t.Errorf("%s: class %s, want %s", name, paceClassNames[got], paceClassNames[want])
			}
		}
	}
	for cls, n := range seen {
		if n == 0 {
			t.Errorf("no case has class %s", paceClassNames[cls])
		}
	}
}

// TestPaceSiteUnmarkedPlayCensus checks which pacer turns the pace site
// counts as a Play no marker vouches for. A caps fetch's fallback request
// is paced as caps, but it is the caller's work: a detail, availability,
// feed or background caller's fetch adds no unmarked Play. An untagged
// caller is counted on both turns. A bare warm-up takes neither turn.
func TestPaceSiteUnmarkedPlayCensus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ctx      func(context.Context) (context.Context, func())
		want     uint64
		fallback bool
	}{
		{"detail", purposeCtx(core.IndexerPurposeDetail), 0, true},
		{"availability", purposeCtx(core.IndexerPurposeAvailability), 0, true},
		{"feed", purposeCtx(core.IndexerPurposeFeed), 0, true},
		{"background", paceCtx(core.WithBackgroundAnalysis), 0, true},
		{"playback", purposeCtx(core.IndexerPurposePlayback), 0, true},
		{"untagged", purposeCtx(""), 2, true},
		{"bare warm-up", purposeCtx(core.IndexerPurposeWarmup), 0, false},
	} {
		before := lane.Unmarked(lane.SitePace)
		trace := runPaceScenario(t, paceScenario{name: tc.name, call: "caps", cold: true, missing: true, ctx: tc.ctx})
		if tc.fallback {
			if sent := slices.IndexFunc(trace, func(l string) bool { return strings.Contains(l, "/api/newznab") }); sent < 0 {
				t.Fatalf("%s: caps did not fall back: %v", tc.name, trace)
			}
		} else if want := []string{"+0s primer", "+0s done err=" + core.ErrForegroundOnly.Error()}; !slices.Equal(trace, want) {
			t.Fatalf("%s: wanted a cold caps refusal with no traffic: %v", tc.name, trace)
		}
		if got := lane.Unmarked(lane.SitePace) - before; got != tc.want {
			t.Errorf("%s caller: %d unmarked Play reports at the pace site, want %d", tc.name, got, tc.want)
		}
	}
}
