package perfharness

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"time"
)

// budget is the latency a class must meet: p95 of the warm phase, the
// single cold request, and p95 under concurrent viewers or a busy writer.
type Budget struct {
	Warm, Cold, Loaded time.Duration
	Gated              bool
}

var Budgets = map[string]Budget{
	classStatic:   {Warm: 50 * time.Millisecond, Cold: 500 * time.Millisecond, Loaded: 150 * time.Millisecond, Gated: true},
	classSignIn:   {Warm: 100 * time.Millisecond, Cold: 500 * time.Millisecond, Loaded: 300 * time.Millisecond, Gated: true},
	classHome:     {Warm: 150 * time.Millisecond, Cold: time.Second, Loaded: 450 * time.Millisecond, Gated: true},
	classBrowse:   {Warm: 150 * time.Millisecond, Cold: time.Second, Loaded: 450 * time.Millisecond, Gated: true},
	classDetail:   {Warm: 150 * time.Millisecond, Cold: time.Second, Loaded: 450 * time.Millisecond, Gated: true},
	classSearch:   {Warm: 150 * time.Millisecond, Cold: time.Second, Loaded: 450 * time.Millisecond, Gated: true},
	classGuide:    {Warm: 150 * time.Millisecond, Cold: time.Second, Loaded: 450 * time.Millisecond, Gated: true},
	classConsole:  {Warm: 250 * time.Millisecond, Cold: 1500 * time.Millisecond, Loaded: 750 * time.Millisecond, Gated: true},
	classState:    {Warm: 150 * time.Millisecond, Cold: time.Second, Loaded: 450 * time.Millisecond, Gated: true},
	classPlayback: {Warm: time.Second, Cold: 3 * time.Second, Loaded: 3 * time.Second},
}

// traceRecord mirrors app.PerfTraceRecord (one line of ETHER_PERF_TRACE).
type TraceRecord struct {
	Registration      string              `json:"registration,omitempty"`
	Unsettled         bool                `json:"unsettled,omitempty"`
	Work              string              `json:"work,omitempty"`
	ParentTag         string              `json:"parentTag,omitempty"`
	MaxRows           int64               `json:"maxRows,omitempty"`
	Tag               string              `json:"tag"`
	Surface           string              `json:"surface"`
	Method            string              `json:"method"`
	Path              string              `json:"path"`
	Status            int                 `json:"status"`
	FailureTiming     *sweepFailureTiming `json:"failureTiming,omitempty"`
	Duration          time.Duration       `json:"duration"`
	Queries           int64               `json:"queries"`
	Writes            int64               `json:"writes"`
	Reads             int64               `json:"reads"`
	WriteTransactions int64               `json:"writeTransactions"`
	Rows              int64               `json:"rows"`
	DBTime            time.Duration       `json:"dbTime"`
	LockWait          time.Duration       `json:"lockWait"`
	AllocBytes        uint64              `json:"allocBytes"`
	Allocs            uint64              `json:"allocs"`
	Statements        []statementStat     `json:"statements"`
}

type statementStat struct {
	SQL   string        `json:"sql"`
	Site  string        `json:"site"`
	Count int64         `json:"count"`
	Rows  int64         `json:"rows"`
	Time  time.Duration `json:"time"`
}

// IncompleteTraceError describes problems found while reading a trace.
type IncompleteTraceError struct {
	Diagnostics []error
}

func (e *IncompleteTraceError) Error() string {
	return "incomplete trace: " + errors.Join(e.Diagnostics...).Error()
}

// MissingTrace checks coverage against the replay, which has the list of
// requests that received a response. Standalone audits have only the trace.
func MissingTrace(results []Result, trace map[string]TraceRecord) error {
	var missing []error
	for _, result := range results {
		if result.Tag == "" || result.Skipped != "" || result.Status == 0 {
			continue
		}
		if _, ok := trace[result.Tag]; !ok {
			missing = append(missing, fmt.Errorf("no trace record for request %q", result.Tag))
		}
	}
	if len(missing) > 0 {
		return &IncompleteTraceError{Diagnostics: missing}
	}
	return nil
}

func ReadTrace(path string) (map[string]TraceRecord, []TraceRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	byTag := map[string]TraceRecord{}
	var untagged []TraceRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	var diagnostics []error
	firstLine := map[string]int{}
	line := 0
	for sc.Scan() {
		line++
		var rec *TraceRecord
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			diagnostics = append(diagnostics, fmt.Errorf("line %d: malformed trace record: %w", line, err))
			continue
		}
		if rec == nil {
			diagnostics = append(diagnostics, fmt.Errorf("line %d: expected a trace record", line))
			continue
		}
		if rec.Tag == "" {
			untagged = append(untagged, *rec)
			continue
		}
		if first, ok := firstLine[rec.Tag]; ok {
			diagnostics = append(diagnostics, fmt.Errorf("line %d: duplicate tag %q (first seen on line %d)", line, rec.Tag, first))
			continue
		}
		firstLine[rec.Tag] = line
		byTag[rec.Tag] = *rec
	}
	if err := sc.Err(); err != nil {
		diagnostics = append(diagnostics, fmt.Errorf("line %d: cannot read trace: %w", line+1, err))
	}
	if len(diagnostics) > 0 {
		return byTag, untagged, &IncompleteTraceError{Diagnostics: diagnostics}
	}
	return byTag, untagged, nil
}

// row is one endpoint's line in the report.
type Row struct {
	Client, Step, Class string
	RowsBound           int
	WritesBound         *int64
	ColdHome            bool
	// Export and Bytes (the median response size): an export step's work
	// is compared per response byte (Step.Export).
	Export bool
	Bytes  int64
	// WritesMax is the most statements that wrote in one request.
	WritesMax                              int64
	Cold, WarmP50, WarmP95, ConcP95, BgP95 time.Duration
	Queries, Writes, Rows                  int64
	AllocBytes, Allocs                     int64
	// The fewest and most statements and rows over the cold and warm
	// passes. A pass may or may not be answered by a cache, so the gate
	// compares the large library's least work with the small one's most.
	QueriesMin, QueriesMax, RowsMin, RowsMax int64
	DBTime, LockWait                         time.Duration
	// Cold is the owner's first pass after the start, First another
	// viewer's first pass (that viewer's caches cold, the server's warm);
	// the most work one request of each took.
	ColdWork, FirstWork Work
	StatementSamples    []StatementSample `json:"-"`
	// The page bound of a listing (ApplyPageBound): its worst request's
	// rows, the rows its rendered titles account for, and their number.
	PageCounted               bool
	PageRows, PageBound       int64
	PageItems                 int
	Status                    string
	Fails                     []string
	Skipped                   string
	SkipCount                 int
	Errors                    []string
	samples                   map[string][]time.Duration
	queries, writes, rowsRead []int64
	allocBytes, allocs        []int64
	bytes                     []int64
	dbTimes, lockWaits        []time.Duration
}

// StatementSample retains the trace for one measured pass.
type StatementSample struct {
	Phase string
	Trace TraceRecord
}

// Work is the database work of one request.
type Work struct {
	Queries, Rows int64
	Samples       int
	DBTime        time.Duration
}

func (w *Work) max(tr TraceRecord) {
	w.Samples++
	w.Queries, w.Rows, w.DBTime = max(w.Queries, tr.Queries), max(w.Rows, tr.Rows), max(w.DBTime, tr.DBTime)
}

// Percentile uses nearest rank. See docs/performance.md for the estimator.
func Percentile[T ~int64](samples []T, p float64) (value T, count int) {
	if len(samples) == 0 {
		return 0, 0
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	rank := int(math.Ceil(float64(len(sorted)) * p))
	return sorted[max(1, rank)-1], len(sorted)
}

func percentile(samples []time.Duration, p float64) time.Duration {
	value, _ := Percentile(samples, p)
	return value
}

func median64(samples []int64) int64 {
	value, _ := Percentile(samples, 0.5)
	return value
}

func durationSample(d time.Duration, n int) string {
	if n == 0 {
		return "– (n=0)"
	}
	if d == 0 {
		return fmt.Sprintf("0ms (n=%d)", n)
	}
	return fmt.Sprintf("%s (n=%d)", ms(d), n)
}

func countSample(v int64, n int) string {
	if n == 0 {
		return "–"
	}
	return fmt.Sprint(v)
}

// summarize groups results by client and step and checks each against its
// class budget. A step with no samples in a phase is not judged for it.
func Summarize(results []Result, trace map[string]TraceRecord, order []Client) []*Row {
	rows := map[string]*Row{}
	var keys []string
	for _, c := range order {
		steps := c.Steps
		if c.SignIn != nil {
			steps = append([]Step{*c.SignIn}, steps...)
		}
		for _, st := range steps {
			k := c.Name + "\x00" + st.Name
			if rows[k] == nil {
				rows[k] = &Row{Client: c.Name, Step: st.Name, Class: st.Class, RowsBound: st.RowsBound, WritesBound: st.WritesBound, ColdHome: st.ColdHome, Export: st.Export, samples: map[string][]time.Duration{}}
				keys = append(keys, k)
			}
		}
	}
	for _, res := range results {
		r := rows[res.Client+"\x00"+res.Step]
		if r == nil {
			continue
		}
		verdict := res.outcome()
		if !verdict.attempted {
			r.SkipCount++
			r.Skipped = res.Skipped
			continue
		}
		if tr, ok := trace[res.Tag]; ok {
			r.StatementSamples = append(r.StatementSamples, StatementSample{Phase: res.Phase, Trace: tr})
		}
		if !verdict.success() {
			if len(r.Errors) < 3 {
				r.Errors = append(r.Errors, fmt.Sprintf("%s %d %s", res.Phase, res.Status, verdict.failure))
			}
			continue
		}
		r.samples[res.Phase] = append(r.samples[res.Phase], res.Dur)
		r.bytes = append(r.bytes, int64(res.Bytes))
		if tr, ok := trace[res.Tag]; ok {
			switch res.Phase {
			case "cold":
				r.ColdWork.max(tr)
			case "first":
				r.FirstWork.max(tr)
			}
		}
		if tr, ok := trace[res.Tag]; ok && (res.Phase == "warm" || res.Phase == "cold") {
			r.queries = append(r.queries, tr.Queries)
			r.writes = append(r.writes, tr.Writes)
			r.rowsRead = append(r.rowsRead, tr.Rows)
			r.allocBytes = append(r.allocBytes, int64(tr.AllocBytes))
			r.allocs = append(r.allocs, int64(tr.Allocs))
			r.dbTimes = append(r.dbTimes, tr.DBTime)
			r.lockWaits = append(r.lockWaits, tr.LockWait)
		}
	}
	out := make([]*Row, 0, len(keys))
	for _, k := range keys {
		r := rows[k]
		b := Budgets[r.Class]
		if s := r.samples["cold"]; len(s) > 0 {
			r.Cold = s[0]
		}
		r.WarmP50 = percentile(r.samples["warm"], 0.5)
		r.WarmP95 = percentile(r.samples["warm"], 0.95)
		r.ConcP95 = percentile(r.samples["concurrent"], 0.95)
		r.BgP95 = percentile(r.samples["background"], 0.95)
		r.Queries, r.Writes, r.Rows = median64(r.queries), median64(r.writes), median64(r.rowsRead)
		r.AllocBytes, r.Allocs = median64(r.allocBytes), median64(r.allocs)
		r.Bytes = median64(r.bytes)
		r.QueriesMin, r.QueriesMax = minMax(r.queries)
		_, r.WritesMax = minMax(r.writes)
		r.RowsMin, r.RowsMax = minMax(r.rowsRead)
		r.DBTime = percentile(r.dbTimes, 0.5)
		r.LockWait = percentile(r.lockWaits, 1)
		check := func(name string, got, limit time.Duration, n int) {
			if n > 0 && got > limit {
				r.Fails = append(r.Fails, fmt.Sprintf("%s %s>%s", name, ms(got), ms(limit)))
			}
		}
		if r.WritesBound != nil {
			for _, sample := range r.StatementSamples {
				if sample.Trace.Writes > *r.WritesBound {
					r.Fails = append(r.Fails, fmt.Sprintf("%s writes %d>%d", sample.Phase, sample.Trace.Writes, *r.WritesBound))
					break
				}
			}
		}
		check("cold", r.Cold, b.Cold, len(r.samples["cold"]))
		check("warm", r.WarmP95, b.Warm, len(r.samples["warm"]))
		check("conc", r.ConcP95, b.Loaded, len(r.samples["concurrent"]))
		check("bg", r.BgP95, b.Loaded, len(r.samples["background"]))
		switch {
		case len(r.Errors) > 0 && b.Gated:
			r.Status = "ERROR"
		case len(r.Errors) > 0:
			r.Status = "info"
		case len(r.samples) == 0 && r.SkipCount > 0:
			r.Status = "SKIP"
		case len(r.samples) == 0:
			r.Status = "INCOMPLETE"
		case !b.Gated:
			r.Status = "info"
		case len(r.Fails) > 0:
			r.Status = "FAIL"
		default:
			r.Status = "ok"
		}
		out = append(out, r)
	}
	return out
}

func ms(d time.Duration) string {
	if d == 0 {
		return "–"
	}
	if d < 10*time.Millisecond {
		return fmt.Sprintf("%.1fms", float64(d)/float64(time.Millisecond))
	}
	return fmt.Sprintf("%dms", d.Milliseconds())
}

func WriteReport(w io.Writer, title string, meta []string, rows []*Row) (failed int) {
	fmt.Fprintf(w, "# %s\n\n", title)
	for _, m := range meta {
		fmt.Fprintf(w, "- %s\n", m)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Allocation counts and bytes are process-wide deltas during each request; concurrent background activity may contribute.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "| client | step | class | cold | warm p50 | warm p95 | concurrent p95 | busy-writer p95 | queries | writes | rows read | db time p50 | lock wait max | allocs | alloc bytes | first viewer max | result |")
	fmt.Fprintln(w, "|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|---|")
	if len(rows) == 0 {
		fmt.Fprintln(w, "Incomplete replay: no steps selected.")
		failed++
	}
	for _, r := range rows {
		status := r.Status
		if len(r.Fails) > 0 {
			status += " " + strings.Join(r.Fails, ", ")
		}
		if r.SkipCount > 0 {
			status += fmt.Sprintf(" (%d skipped: %s)", r.SkipCount, oneLine(r.Skipped))
		}
		if len(r.Errors) > 0 {
			status += " " + strings.ReplaceAll(strings.Join(r.Errors, "; "), "|", "/")
		}
		if r.Status == "FAIL" || r.Status == "ERROR" || r.Status == "INCOMPLETE" {
			failed++
		}
		workN := len(r.queries)
		first := durationSample(percentile(r.samples["first"], 1), len(r.samples["first"]))
		if r.FirstWork.Samples > 0 {
			first += fmt.Sprintf(", %d queries, %d rows, %s DB", r.FirstWork.Queries, r.FirstWork.Rows,
				durationSample(r.FirstWork.DBTime, r.FirstWork.Samples))
		}
		fmt.Fprintf(w, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
			r.Client, strings.ReplaceAll(r.Step, "|", "/"), r.Class,
			durationSample(r.Cold, len(r.samples["cold"])), durationSample(r.WarmP50, len(r.samples["warm"])),
			durationSample(r.WarmP95, len(r.samples["warm"])), durationSample(r.ConcP95, len(r.samples["concurrent"])),
			durationSample(r.BgP95, len(r.samples["background"])),
			countSample(r.Queries, workN), countSample(r.Writes, workN), countSample(r.Rows, workN),
			durationSample(r.DBTime, workN), durationSample(r.LockWait, workN), countSample(r.Allocs, workN), countSample(r.AllocBytes, workN), first, status)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Budgets (p95): ")
	for _, c := range []string{classStatic, classSignIn, classHome, classBrowse, classDetail, classSearch, classGuide, classConsole, classState, classPlayback} {
		b := Budgets[c]
		gate := "gated"
		if !b.Gated {
			gate = "reported only"
		}
		fmt.Fprintf(w, "- %s: warm %s, cold %s, loaded %s (%s)\n", c, ms(b.Warm), ms(b.Cold), ms(b.Loaded), gate)
	}
	return failed
}

func minMax(xs []int64) (lo, hi int64) {
	for i, x := range xs {
		if i == 0 || x < lo {
			lo = x
		}
		if i == 0 || x > hi {
			hi = x
		}
	}
	return lo, hi
}
