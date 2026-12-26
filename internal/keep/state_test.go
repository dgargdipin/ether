package keep

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the golden state tables in testdata")

// golden compares got with testdata/name, or rewrites it with -update.
func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to write it)", err)
	}
	if string(want) == got {
		return
	}
	wl, gl := strings.Split(string(want), "\n"), strings.Split(got, "\n")
	for i := 0; i < len(wl) || i < len(gl); i++ {
		var w, g string
		if i < len(wl) {
			w = wl[i]
		}
		if i < len(gl) {
			g = gl[i]
		}
		if w != g {
			t.Fatalf("%s line %d:\n want %s\n got  %s", name, i+1, w, g)
		}
	}
}

func yn(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

var pinNames = [...]string{"none", "held", "unavailable"}

// views generates every input the rules read: each binding, each way the
// routes can stand together, each job outcome, pin, payload and loss count
// up to the threshold.
func views() []view {
	var out []view
	for _, bound := range []bool{false, true} {
		for h := heldNone; h <= heldUncovered; h++ {
			for _, job := range jobOutcomes {
				for pin := PinNone; pin <= PinUnavailable; pin++ {
					for _, payload := range []bool{false, true} {
						for losses := 0; losses <= RepeatedLosses; losses++ {
							out = append(out, view{bound: bound, held: h, job: job, pin: pin, payload: payload, losses: losses})
						}
					}
				}
			}
		}
	}
	return out
}

func jobName(j JobOutcome) string {
	if j == JobNone {
		return "none"
	}
	return string(j)
}

// TestStateSweepMatchesGolden runs the rules over every generated input
// and compares the whole table with testdata/state.golden. A change to
// any rule shows as a diff of that table.
func TestStateSweepMatchesGolden(t *testing.T) {
	var b strings.Builder
	b.WriteString("# bound held job pin payload losses -> state\n")
	for _, v := range views() {
		fmt.Fprintf(&b, "%s %s %s %s %s %d -> %s\n", yn(v.bound), v.held, jobName(v.job), pinNames[v.pin], yn(v.payload), v.losses, decide(v))
	}
	golden(t, "state.golden", b.String())
}

// TestStateSweepInvariants checks, over the same generated inputs, the
// promises the plan makes whatever the rule order.
func TestStateSweepInvariants(t *testing.T) {
	for _, v := range views() {
		s := decide(v)
		usable := v.pin != PinUnavailable
		if s.Need == NeedRemovedRepeatedly && (v.job != JobNone || v.bound && v.held != heldGone) {
			t.Errorf("repeated loss while active or held: %+v", v)
		}
		switch s.Kind {
		case Ready:
			if !v.bound || v.held != heldPresent || !v.payload || !usable || s.Detail != NoDetail || s.Need != NoNeed {
				t.Errorf("%+v: ready without a bound, present, stored release: %s", v, s)
			}
		case NotHeld:
			if s.Detail == NoDetail || s.Need != NoNeed {
				t.Errorf("%+v: not held without exactly one detail: %s", v, s)
			}
		case NeedsYou:
			if s.Need == NoNeed || s.Detail != NoDetail {
				t.Errorf("%+v: needs you without exactly one reason: %s", v, s)
			}
		default:
			t.Errorf("%+v: no state", v)
		}
		// A healthy bound release is Ready whatever a job says.
		if v.bound && v.held == heldPresent && v.payload && usable && s.Kind != Ready {
			t.Errorf("%+v: a bound, present, stored release is %s", v, s)
		}
		// A strict pin that cannot be had always asks the owner.
		if v.pin == PinUnavailable && s != (State{Kind: NeedsYou, Need: NeedPinUnavailable}) {
			t.Errorf("%+v: unavailable pin gives %s", v, s)
		}
		// Waits are waits: never a "needs you", never a skip.
		if v.job == JobWaiting && usable && s.Kind == NeedsYou {
			t.Errorf("%+v: a wait asks the owner: %s", v, s)
		}
		// An unreleased title is not held yet, not a failure.
		if v.job == JobUnreleased && !v.bound && usable && s != (State{Kind: NotHeld, Detail: NotReleased}) {
			t.Errorf("%+v: unreleased gives %s", v, s)
		}
		// Nothing to look for: a job that gave up asks the owner.
		if v.job == JobExhausted && usable && !(v.bound && v.held == heldPresent && v.payload) && s.Need != NeedNothingAdded {
			t.Errorf("%+v: exhausted job gives %s", v, s)
		}
	}
}

var routeStatuses = []RouteStatus{RoutePresent, RouteCached, RoutePending, RouteGone}

func fileRoutes() []FileRoute {
	var routes []FileRoute
	for _, status := range routeStatuses {
		for _, covers := range []bool{false, true} {
			routes = append(routes, FileRoute{status, covers})
		}
	}
	return routes
}

func TestReadyRequiresSameRouteCoverage(t *testing.T) {
	for _, a := range fileRoutes() {
		for _, b := range fileRoutes() {
			in := Input{Bound: true, Payload: true, Routes: []FileRoute{a, b}}
			ready := func(r FileRoute) bool { return r.Covers && (r.Status == RoutePresent || r.Status == RouteCached) }
			if got := StateOf(in); (got.Kind == Ready) != (ready(a) || ready(b)) {
				t.Errorf("%+v gave %s", in, got)
			}
		}
	}
}

// TestRoutesHeldSweepMatchesGolden takes every list of up to three route
// statuses together and compares with testdata/routes.golden.
func TestRoutesHeldSweepMatchesGolden(t *testing.T) {
	var b strings.Builder
	b.WriteString("# routes -> held\n")
	var walk func(prefix []FileRoute)
	walk = func(prefix []FileRoute) {
		names := make([]string, len(prefix))
		for i, r := range prefix {
			names[i] = fmt.Sprintf("%s/%s", r.Status, yn(r.Covers))
		}
		list := strings.Join(names, ",")
		if list == "" {
			list = "-"
		}
		fmt.Fprintf(&b, "%s -> %s\n", list, routesHeld(prefix))
		if len(prefix) == 3 {
			return
		}
		for _, r := range fileRoutes() {
			walk(append(append([]FileRoute(nil), prefix...), r))
		}
	}
	walk(nil)
	golden(t, "routes.golden", b.String())
}

// TestStateOfReadsRoutesTogether: StateOf is decide over the routes taken
// together, for every generated route list.
func TestStateOfReadsRoutesTogether(t *testing.T) {
	lists := [][]FileRoute{nil}
	for _, a := range fileRoutes() {
		lists = append(lists, []FileRoute{a})
		for _, b := range fileRoutes() {
			lists = append(lists, []FileRoute{a, b})
		}
	}
	for _, routes := range lists {
		for _, v := range views() {
			if v.held != routesHeld(routes) {
				continue
			}
			in := Input{Bound: v.bound, Routes: routes, Job: v.job, Pin: v.pin, Payload: v.payload, Losses: v.losses}
			if got, want := StateOf(in), decide(v); got != want {
				t.Fatalf("%+v: StateOf %s, decide %s", in, got, want)
			}
		}
	}
}

func TestLossesWithin(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	losses := []time.Time{
		now.Add(-LossWindow - time.Second), // outside
		now.Add(-LossWindow + time.Second), // inside
		now.Add(-time.Hour),                // inside
		now,                                // inside
		now.Add(time.Hour),                 // after now: not counted
	}
	if got := LossesWithin(losses, now); got != 3 {
		t.Fatalf("LossesWithin = %d, want 3", got)
	}
}

func TestGoneFromAccount(t *testing.T) {
	in := Input{Bound: true, Routes: []FileRoute{{Status: RouteGone}}, Payload: true}
	if s := StateOf(in); s.Need != NeedGoneFromAccount {
		t.Fatal(s)
	}
	in.Losses = RepeatedLosses
	if s := StateOf(in); s.Need != NeedRemovedRepeatedly {
		t.Fatal(s)
	}
	in.Bound = false
	in.Routes = nil
	if s := StateOf(in); s.Need != NeedRemovedRepeatedly {
		t.Fatal(s)
	}
	in.Losses = 0
	if s := StateOf(in); s.Detail != Looking {
		t.Fatal(s)
	}
}

func TestActiveJobOrder(t *testing.T) {
	for _, tc := range []struct {
		route RouteStatus
		job   JobOutcome
		want  Detail
	}{
		{RoutePending, JobWaiting, Downloading},
		{RouteGone, JobDownloading, Downloading},
		{RouteGone, JobWaiting, Waiting},
		{RouteGone, JobLooking, LookingAnother},
	} {
		if s := StateOf(Input{Bound: true, Routes: []FileRoute{{Status: tc.route, Covers: true}}, Job: tc.job, Losses: RepeatedLosses}); s.Detail != tc.want {
			t.Errorf("%+v: %s", tc, s)
		}
	}
}
