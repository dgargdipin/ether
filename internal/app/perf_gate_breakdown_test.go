package app

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/perfharness"
)

// perfReplayClock attributes a gate replay's wall time: the requests
// themselves, the wait for each earlier request's deferred trace to settle,
// and the wait for background work before each step. It only reports; no
// result depends on a duration.
type perfReplayClock struct {
	mu    sync.Mutex
	start time.Time
	steps []perfReplayWait
}

type perfReplayWait struct {
	phase, client, step string
	trace, quiesce      time.Duration
}

func newPerfReplayClock() *perfReplayClock { return &perfReplayClock{start: time.Now()} }

func (c *perfReplayClock) record(phase, client, step string, trace, quiesce time.Duration) {
	c.mu.Lock()
	c.steps = append(c.steps, perfReplayWait{phase: phase, client: client, step: step, trace: trace, quiesce: quiesce})
	c.mu.Unlock()
}

// log writes the replay's per-phase breakdown and its largest costs, so a
// slow CI replay names its cause in the job log without a local rerun.
func (c *perfReplayClock) log(t *testing.T, name string, results []perfharness.Result, byTag map[string]perfharness.TraceRecord) {
	t.Helper()
	c.mu.Lock()
	steps := slices.Clone(c.steps)
	c.mu.Unlock()
	type phaseTotals struct {
		steps, queries           int64
		wall, trace, quiesce, db time.Duration
	}
	var order []string
	phases := map[string]*phaseTotals{}
	phase := func(name string) *phaseTotals {
		p := phases[name]
		if p == nil {
			p = &phaseTotals{}
			phases[name] = p
			order = append(order, name)
		}
		return p
	}
	for _, s := range steps {
		p := phase(s.phase)
		p.trace += s.trace
		p.quiesce += s.quiesce
	}
	for _, res := range results {
		p := phase(res.Phase)
		p.steps++
		p.wall += res.Dur
		if rec, ok := byTag[res.Tag]; ok {
			p.queries += rec.Queries
			p.db += rec.DBTime
		}
	}
	var total phaseTotals
	var b strings.Builder
	fmt.Fprintf(&b, "%s: replay breakdown (requests | deferred trace settle | quiesce before step | statements, db time)\n", name)
	for _, n := range order {
		p := phases[n]
		total.steps += p.steps
		total.wall += p.wall
		total.trace += p.trace
		total.quiesce += p.quiesce
		total.queries += p.queries
		total.db += p.db
		fmt.Fprintf(&b, "  %-6s %4d steps  requests %-10s  trace settle %-10s  quiesce %-10s  %7d statements, db %s\n",
			n, p.steps, perfRound(p.wall), perfRound(p.trace), perfRound(p.quiesce), p.queries, perfRound(p.db))
	}
	wall := time.Since(c.start)
	fmt.Fprintf(&b, "  total  %4d steps  requests %-10s  trace settle %-10s  quiesce %-10s  %7d statements, db %s; replay wall %s, other %s\n",
		total.steps, perfRound(total.wall), perfRound(total.trace), perfRound(total.quiesce), total.queries, perfRound(total.db),
		perfRound(wall), perfRound(wall-total.wall-total.trace-total.quiesce))

	slices.SortFunc(steps, func(x, y perfReplayWait) int { return cmp.Compare(y.trace+y.quiesce, x.trace+x.quiesce) })
	b.WriteString("  longest waits before a step (trace settle + quiesce):\n")
	for _, s := range steps[:min(10, len(steps))] {
		fmt.Fprintf(&b, "    %-10s %s %s / %s (trace %s, quiesce %s)\n", perfRound(s.trace+s.quiesce), s.phase, s.client, s.step, perfRound(s.trace), perfRound(s.quiesce))
	}

	slow := slices.Clone(results)
	slices.SortFunc(slow, func(x, y perfharness.Result) int { return cmp.Compare(y.Dur, x.Dur) })
	b.WriteString("  longest requests:\n")
	for _, res := range slow[:min(10, len(slow))] {
		fmt.Fprintf(&b, "    %-10s %s %s / %s: %d\n", perfRound(res.Dur), res.Phase, res.Client, res.Step, res.Status)
	}

	// Statements by fingerprint: the same hash the server's "client database
	// budget exceeded" warning logs, with the call site that ran it.
	type statementTotals struct {
		site        string
		count, rows int64
		time        time.Duration
	}
	byHash := map[string]*statementTotals{}
	for _, rec := range byTag {
		for _, st := range rec.Statements {
			sum := sha256.Sum256([]byte(strings.Join(strings.Fields(st.SQL), " ")))
			hash := hex.EncodeToString(sum[:6])
			s := byHash[hash]
			if s == nil {
				s = &statementTotals{site: st.Site}
				byHash[hash] = s
			}
			s.count += st.Count
			s.rows += st.Rows
			s.time += st.Time
		}
	}
	hashes := make([]string, 0, len(byHash))
	for h := range byHash {
		hashes = append(hashes, h)
	}
	slices.SortFunc(hashes, func(x, y string) int { return cmp.Compare(byHash[y].time, byHash[x].time) })
	b.WriteString("  statements by total time:\n")
	for _, h := range hashes[:min(10, len(hashes))] {
		s := byHash[h]
		fmt.Fprintf(&b, "    %-10s %s x%d, %d rows, %s\n", perfRound(s.time), h, s.count, s.rows, s.site)
	}
	t.Log(b.String())
}

func perfRound(d time.Duration) time.Duration { return d.Round(time.Millisecond) }
