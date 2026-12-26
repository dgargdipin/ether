package runner

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

func TestTransitionSweep(t *testing.T) {
	data := must(os.ReadFile("testdata/transitions.golden"))
	table := map[string][]string{}
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		table[fields[0]] = fields[1:]
	}
	now := time.Unix(10000, 0)
	events := []event{{action: claim}, {action: renew}, {action: cancel}, {action: recoverExpired}, {action: restart}}
	finishEvent := func(v Verdict) event {
		return event{action: finish, result: Result{Verdict: v, ResumeRelease: "choice", Attempts: []keep.Attempt{{ReleaseID: "old", Outcome: "again"}, {ReleaseID: "new", Outcome: "seen"}}}}
	}
	for _, v := range []Verdict{Matched, Retry, Downloading, Unreleased, AwaitingAdd, AccountUnreadable, Picked, Retry} {
		events = append(events, finishEvent(v))
	}
	events[len(events)-1].result.Err = core.ErrWaitingForSlot
	empty := finishEvent(AwaitingAdd)
	empty.result.ResumeRelease = ""
	events = append(events, empty, finishEvent(Unverified))
	for _, status := range []keep.JobStatus{keep.JobQueued, keep.JobParked, keep.JobRunning, keep.JobDone, keep.JobFailed, keep.JobCancelled} {
		leases, deadlines := []string{"-"}, []string{"-"}
		switch status {
		case keep.JobRunning:
			leases = []string{"ours", "other", "expired", "boundary"}
		case keep.JobQueued, keep.JobParked:
			deadlines = []string{"due", "later"}
		}
		for _, l := range leases {
			for _, rev := range []string{"ok", "stale"} {
				for _, due := range deadlines {
					key := fmt.Sprintf("%s/%s/%s/%s", status, l, rev, due)
					want := table[key]
					if len(want) != len(events) {
						t.Fatal(key, want)
					}
					delete(table, key)
					sweepRow(t, key, status, l, rev, due, events, want, now)
				}
			}
		}
	}
	if len(table) != 0 {
		t.Fatal("unused golden rows", table)
	}
}

func sweepRow(t *testing.T, key string, status keep.JobStatus, l, rev, due string, events []event, want []string, now time.Time) {
	for _, outcome := range []keep.JobOutcome{keep.JobNone, keep.JobLooking, keep.JobLookingAnother, keep.JobDownloading, keep.JobWaiting, keep.JobWaitedTooLong, keep.JobExhausted, keep.JobUnreleased} {
		j := keep.Job{ID: 1, KeepID: 2, TitleKey: core.MovieKey(1), Status: status, Outcome: outcome, ResumeRelease: "previous", Tried: 1, Attempts: []keep.Attempt{{ReleaseID: "old", Outcome: "seen"}}}
		if l != "-" {
			j.OwnerNode = "a"
			j.LeaseUntil = now.Add(time.Minute)
		}
		switch l {
		case "other":
			j.OwnerNode = "b"
		case "expired":
			j.LeaseUntil = now.Add(-time.Millisecond)
		case "boundary":
			j.LeaseUntil = now
		}
		if due == "later" {
			if status == keep.JobQueued {
				j.RetryAt = now.Add(time.Minute)
			} else {
				j.WaitUntil = now.Add(time.Minute)
			}
		}
		for i, e := range events {
			e.now, e.node, e.current = now, "a", rev == "ok"
			next, ok := transition(j, e)
			got := symbol(next, ok)
			if next.ResumeRelease == "" {
				got += "-"
			}
			if got != want[i] {
				t.Fatalf("%s outcome=%s column=%d got %s want %s: %+v", key, outcome, i, got, want[i], next)
			}
			checkTransition(t, j, e, next, ok)
		}
	}
}

func checkTransition(t *testing.T, j keep.Job, e event, next keep.Job, ok bool) {
	if !ok && !reflect.DeepEqual(j, next) {
		t.Fatal("ignored event mutated job")
	}
	if next.ID != j.ID || next.KeepID != j.KeepID || next.TitleKey != j.TitleKey || next.Adds != 0 || next.Tried < j.Tried || len(next.Attempts) < len(j.Attempts) || !slices.Equal(next.Attempts[:len(j.Attempts)], j.Attempts) {
		t.Fatal("identity or history", next)
	}
	if !ok {
		return
	}
	if j.Status == keep.JobDone || j.Status == keep.JobFailed || j.Status == keep.JobCancelled {
		t.Fatal("resurrection")
	}
	if next.Status == keep.JobRunning {
		if next.OwnerNode != "a" || !next.LeaseUntil.Equal(e.now.Add(90*time.Second)) {
			t.Fatal("lease", next)
		}
	} else if next.OwnerNode != "" || !next.LeaseUntil.IsZero() {
		t.Fatal("retained lease")
	}
	if e.action == finish && next.Status != keep.JobCancelled {
		if next.Tried != 2 || len(next.Attempts) != 3 || next.ResumeRelease != "" && next.ResumeRelease != "choice" {
			t.Fatal("lost progress", next)
		}
		if next.Status == keep.JobParked && !next.WaitUntil.After(e.now) {
			t.Fatal("busy retry")
		}
		if j.Outcome == keep.JobUnreleased || e.result.Verdict == Unreleased {
			if keep.StateOf(keep.Input{Job: next.Outcome}).Kind == keep.NeedsYou {
				t.Fatal("unreleased timed out")
			}
		}
	}
}

func symbol(j keep.Job, ok bool) string {
	if !ok {
		return "."
	}
	switch j.Status {
	case keep.JobRunning:
		return "L"
	case keep.JobCancelled:
		return "X"
	case keep.JobQueued:
		return "Q"
	case keep.JobDone:
		if j.Outcome == keep.JobNone {
			return "D"
		}
	case keep.JobParked:
		switch j.Outcome {
		case keep.JobDownloading:
			return "B"
		case keep.JobUnreleased:
			return "U"
		case keep.JobWaiting:
			return map[string]string{"": "W", keep.ReasonUnverified: "V", keep.ReasonAwaitingAdd: "A", keep.ReasonPicked: "P", keep.ReasonAccountUnreadable: "I", keep.ReasonWaitingForSlot: "S"}[j.Reason]
		}
	}
	return "?"
}

func TestDelays(t *testing.T) {
	for _, elapsed := range []time.Duration{0, time.Minute, time.Hour, 24 * time.Hour} {
		a, b := keep.Backoff(elapsed, 0), keep.Backoff(elapsed, 0.99)
		if a < 30*time.Second || b > 30*time.Minute || a >= b {
			t.Fatal(elapsed, a, b)
		}
	}
	now := time.Unix(10000, 0)
	for _, tc := range []struct {
		r    Result
		want time.Duration
	}{
		{Result{Verdict: AwaitingAdd}, 6 * time.Hour},
		{Result{Verdict: Unreleased}, 7 * 24 * time.Hour},
		{Result{Verdict: Unreleased, ReleaseDate: now.Add(7 * 24 * time.Hour)}, 24 * time.Hour},
		{Result{Err: &core.SourceCooldownError{Until: now.Add(4 * time.Hour)}}, 4 * time.Hour},
	} {
		got := resolve(keep.Job{}, event{now: now, result: tc.r})
		if got.WaitUntil.Sub(now) != tc.want {
			t.Fatal(got)
		}
	}
}

func TestPickBackoff(t *testing.T) {
	now := time.Unix(1e6, 0)
	j := keep.Job{Reason: keep.ReasonPicked, WaitingSince: now.Add(-time.Hour)}
	got := resolve(j, event{now: now, result: Result{Verdict: AccountUnreadable}})
	if got.WaitingSince != j.WaitingSince || got.WaitUntil.Sub(now) < 20*time.Minute {
		t.Fatal(got)
	}
}

func TestResumeAfterRematch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result Result
		want   string
	}{
		{"unreleased", Result{Verdict: Unreleased}, ""},
		{"none", Result{Verdict: AwaitingAdd}, ""},
		{"replacement", Result{Verdict: AwaitingAdd, ResumeRelease: "new"}, "new"},
		{"unreadable", Result{Verdict: AccountUnreadable}, "old"},
		{"retry", Result{Verdict: Retry}, "old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, reason := range []string{keep.ReasonAwaitingAdd, keep.ReasonPicked} {
				j := keep.Job{ResumeRelease: "old", Reason: reason}
				got := resolve(j, event{result: tc.result})
				want := tc.want
				if reason == keep.ReasonPicked {
					want = "old"
				}
				if got.ResumeRelease != want {
					t.Errorf("%s resumed %q, want %q", reason, got.ResumeRelease, want)
				}
			}
		})
	}
}

func TestResumePickedProgress(t *testing.T) {
	j := keep.Job{Reason: keep.ReasonPicked, ResumeRelease: `{"v":1,"source":"a","release":"pick"}`}
	for _, resume := range []string{`{"v":1,"source":"a","release":"pick","next":16,"prefix":"x"}`, `{"v":1,"source":"b","release":"pick"}`, `{"v":1,"source":"a","release":"other"}`} {
		got := resolve(j, event{result: Result{Verdict: Retry, ResumeRelease: resume}})
		want := j.ResumeRelease
		if strings.Contains(resume, "next") {
			want = resume
		}
		if got.ResumeRelease != want || got.Reason != keep.ReasonPicked {
			t.Errorf("got %s, want %s", got.ResumeRelease, want)
		}
	}
}

func TestKeepPassiveWait(t *testing.T) {
	now := time.Unix(10000, 0)
	for _, picked := range []bool{false, true} {
		for _, v := range []Verdict{Retry, Downloading, AccountUnreadable, AwaitingAdd, Unverified} {
			j := keep.Job{Status: keep.JobRunning}
			if picked {
				j.Reason = keep.ReasonPicked
				j.ResumeRelease = "choice"
			}
			a := keep.Attempt{ReleaseID: "id", Outcome: "health-unverified"}
			b := keep.Attempt{ReleaseID: "id", Outcome: "changed"}
			e := event{now: now, result: Result{Verdict: v, Attempts: []keep.Attempt{a, a, b, b}}}
			j = resolve(j, e)
			e.result.Attempts = []keep.Attempt{b}
			j = resolve(j, e)
			if !slices.Equal(j.Attempts, []keep.Attempt{a, b}) || j.Tried != 1 {
				t.Errorf("verdict %v history %v", v, j.Attempts)
			}
			if v == Unverified {
				_, due := transition(j, event{action: claim, current: true, node: "n", now: now.AddDate(100, 0, 0)})
				if due || j.Status != keep.JobParked || picked && j.Reason != keep.ReasonPicked {
					t.Errorf("passive job became due %+v", j)
				}
			}
		}
	}
}

func TestKeepObservationLimit(t *testing.T) {
	for _, mode := range []string{"alternating", "new releases"} {
		t.Run(mode, func(t *testing.T) {
			receipt := keep.Attempt{ReleaseID: "receipt", Outcome: "added"}
			j := keep.Job{Attempts: []keep.Attempt{receipt}, Adds: 1, Tried: 1}
			for i := range 260 {
				id := "item"
				if mode == "new releases" {
					id = fmt.Sprint(i)
				}
				j = resolve(j, event{result: Result{Verdict: Retry, Attempts: []keep.Attempt{{ReleaseID: id, Outcome: fmt.Sprint(i % 2)}}}})
			}
			if len(j.Attempts) != 256 || j.Attempts[0] != receipt || j.Tried > 256 {
				t.Fatal(len(j.Attempts), j.Tried)
			}
		})
	}
}

func TestKeepMissingRankWaits(t *testing.T) {
	// A missing ranking input is retryable for as long as the source
	// stays down. It consumes no add attempt and needs no owner action.
	for _, picked := range []bool{false, true} {
		j := keep.Job{}
		if picked {
			j.Reason = keep.ReasonPicked
			j.ResumeRelease = "choice"
		}
		for day := range 31 {
			now := time.Unix(1800000000, 0).AddDate(0, 0, day)
			j = resolve(j, event{now: now, result: Result{Verdict: Retry, Err: core.ErrSourceUnavailable}})
			state := keep.StateOf(keep.Input{Job: j.Outcome})
			if j.Adds != 0 || j.Status != keep.JobParked || state.Kind != keep.NotHeld || state.Detail != keep.Waiting {
				t.Fatal(day, j, state)
			}
		}
	}
}

// A verdict records the coverage its search had; a retry keeps the last one,
// since an incomplete search says nothing about it.
func TestCoverageFollowsVerdicts(t *testing.T) {
	for _, tc := range []struct {
		result Result
		want   string
	}{
		{Result{Verdict: Matched, Coverage: "signed-out"}, "signed-out"},
		{Result{Verdict: AwaitingAdd, Coverage: "tunnel"}, "tunnel"},
		{Result{Verdict: AwaitingAdd}, ""},
		{Result{Verdict: Unverified}, ""},
		{Result{Verdict: Downloading, Coverage: "source-limit"}, "source-limit"},
		{Result{Verdict: Unreleased}, ""},
		{Result{Verdict: Retry, Coverage: "tunnel"}, "old"},
		{Result{Verdict: AccountUnreadable}, "old"},
		{Result{Err: core.ErrSourceUnavailable}, "old"},
	} {
		got := resolve(keep.Job{Coverage: "old"}, event{result: tc.result})
		if got.Coverage != tc.want {
			t.Errorf("%v: coverage %q, want %q", tc.result.Verdict, got.Coverage, tc.want)
		}
	}
}

// No step result is written already due: every job left waiting either
// waits passively or is due strictly after the time it was written, so the
// loop never re-runs a job in a busy loop.
func TestNoResultIsDueWhenWritten(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	past := now.Add(-time.Minute)
	for _, tc := range []struct {
		name string
		r    Result
	}{
		{"retry", Result{Verdict: Retry}},
		{"downloading", Result{Verdict: Downloading}},
		{"awaiting add", Result{Verdict: AwaitingAdd}},
		{"picked", Result{Verdict: Picked}},
		{"unreleased, no date", Result{Verdict: Unreleased}},
		{"unreleased, date passed", Result{Verdict: Unreleased, ReleaseDate: past}},
		{"unreleased, date now", Result{Verdict: Unreleased, ReleaseDate: now}},
		{"account unreadable", Result{Verdict: AccountUnreadable}},
		{"unverified", Result{Verdict: Unverified}},
		{"slot wait", Result{Err: core.ErrWaitingForSlot}},
		{"cooldown already over", Result{Err: &core.SourceCooldownError{Until: past, Cause: core.ErrSourceUnavailable}}},
		{"cooldown ending now", Result{Err: &core.SourceCooldownError{Until: now, Cause: core.ErrSourceUnavailable}}},
		{"plain error", Result{Err: errors.New("timeout")}},
		{"permanent error", Result{Err: Permanent(core.ErrNotFound)}},
	} {
		for _, reason := range []string{"", keep.ReasonPicked} {
			for _, jitter := range []float64{0, 0.999} {
				j := keep.Job{ID: 1, Status: keep.JobRunning, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), Reason: reason, WaitingSince: now.Add(-48 * time.Hour)}
				next, ok := transition(j, event{action: finish, node: "a", now: now, current: true, result: tc.r, jitter: jitter})
				if !ok {
					t.Fatalf("%s: not applied", tc.name)
				}
				switch {
				case next.Status == keep.JobDone:
				case next.Status == keep.JobParked && next.WaitUntil.Equal(keep.Passive):
				case next.Status == keep.JobParked && next.WaitUntil.After(now) && !next.RetryAt.After(next.WaitUntil):
				default:
					t.Errorf("%s (reason %q): written %s, retry %v, wait %v at %v", tc.name, reason, next.Status, next.RetryAt, next.WaitUntil, now)
				}
			}
		}
	}
}

func TestExhausted(t *testing.T) {
	now := time.Unix(2000000000, 0)
	for _, adds := range []int{1, keep.MaxAdds} {
		j := resolve(keep.Job{Adds: adds}, event{now: now, result: Result{Verdict: Exhausted}})
		if j.Outcome != keep.JobExhausted || adds == keep.MaxAdds && j.Status != keep.JobFailed || adds < keep.MaxAdds && (j.Status != keep.JobParked || !j.WaitUntil.Equal(now.Add(24*time.Hour))) {
			t.Error(adds, j)
		}
	}
}

func TestDownloadStreak(t *testing.T) {
	now := time.Unix(10000, 0)
	for _, elapsed := range []time.Duration{0, 10 * time.Minute, time.Hour} {
		j := keep.Job{Outcome: keep.JobDownloading, WaitingSince: now.Add(-elapsed)}
		got := resolve(j, event{now: now, result: Result{Verdict: Downloading}})
		if got.WaitingSince != j.WaitingSince || got.WaitUntil.Sub(now) != max(keep.DownloadRecheck, keep.Backoff(elapsed, 0)) {
			t.Fatal(elapsed, got)
		}
	}
}
