package perfharness

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/textclip"
)

// BaselineRow is one step's measurements against one server: its cold
// request (the first a freshly restarted server answered), warm latency
// percentiles, response sizes, and the server's CPU time and block IO per
// request. It is what etherperf baseline writes, for PMS and for Ether
// alike, and what etherperf compare reads.
type BaselineRow struct {
	Client string `json:"client"`
	Step   string `json:"step"`
	Class  string `json:"class"`
	// Status, Skipped and Error summarize both phases for older readers.
	// The phase outcomes carry the counts and reasons used by comparisons.
	Status  int    `json:"status"`
	Skipped string `json:"skipped,omitempty"`
	Error   string `json:"error,omitempty"`

	ColdOutcome  *BaselineOutcome `json:"coldOutcome,omitempty"`
	WarmOutcome  *BaselineOutcome `json:"warmOutcome,omitempty"`
	ColdCounters resourceCounters `json:"coldCounters,omitempty"`
	WarmCPUN     int              `json:"warmCpuN,omitempty"`
	WarmReadN    int              `json:"warmReadN,omitempty"`
	WarmWriteN   int              `json:"warmWriteN,omitempty"`
	QueryN       int              `json:"queryN,omitempty"`

	Cold      time.Duration `json:"cold"`
	ColdCPU   time.Duration `json:"coldCpu"`
	ColdRead  int64         `json:"coldReadBytes"`
	ColdWrite int64         `json:"coldWriteBytes"`

	WarmN     int           `json:"warmN"`
	WarmP50   time.Duration `json:"warmP50"`
	WarmP95   time.Duration `json:"warmP95"`
	WarmCPU   time.Duration `json:"warmCpuMedian"`
	WarmRead  int64         `json:"warmReadBytesMedian"`
	WarmWrite int64         `json:"warmWriteBytesMedian"`

	Bytes     int `json:"bytes"`
	GzipBytes int `json:"gzipBytes"`
	WireBytes int `json:"wireBytes"`
	Items     int `json:"items"`
	TotalSize int `json:"totalSize"`

	// Queries is the median statement count per request, when the server
	// wrote a perf trace (Ether only).
	Queries int64 `json:"queries,omitempty"`
}

// BaselineOutcome records successes, failures and skips in one phase.
type BaselineOutcome struct {
	Succeeded  int    `json:"succeeded"`
	Failed     int    `json:"failed"`
	Skipped    int    `json:"skipped"`
	Status     int    `json:"status"`
	Error      string `json:"error,omitempty"`
	SkipReason string `json:"skipReason,omitempty"`
}

func (p *BaselineOutcome) observe(res Result) bool {
	verdict := res.outcome()
	switch {
	case !verdict.attempted:
		p.Skipped++
		p.SkipReason = firstReason(p.SkipReason, res.Skipped)
	case !verdict.success():
		p.Failed++
		p.Error = firstReason(p.Error, verdict.failure)
	default:
		p.Succeeded++
		if p.Status == 0 || res.Status < p.Status {
			p.Status = res.Status
		}
		return true
	}
	return false
}

func firstReason(a, b string) string {
	if a == "" || (b != "" && b < a) {
		return b
	}
	return a
}

func (p *BaselineOutcome) describe(value string) string {
	if p == nil {
		return value // baseline written before per-phase outcomes
	}
	var parts []string
	if p.Succeeded > 0 {
		parts = append(parts, value)
	}
	if p.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed (%s)", p.Failed, oneLine(p.Error)))
	}
	if p.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped (%s)", p.Skipped, oneLine(p.SkipReason)))
	}
	if len(parts) == 0 {
		return "not run"
	}
	return strings.Join(parts, ", ")
}

// SummarizeBaseline groups a measured replay's results by client and step.
// Only the cold and warm phases count; others (discovery, priming) do not.
func SummarizeBaseline(results []Result, trace map[string]TraceRecord, order []Client) []BaselineRow {
	type acc struct {
		row             BaselineRow
		warm, cpu       []time.Duration
		read, write     []int64
		bytes, gz, wire []int64
		queries         []int64
	}
	byKey := map[string]*acc{}
	var keys []string
	for _, c := range order {
		for _, st := range c.Steps {
			k := c.Name + "\x00" + st.Name
			if byKey[k] == nil {
				byKey[k] = &acc{row: BaselineRow{Client: c.Name, Step: st.Name, Class: st.Class, ColdOutcome: &BaselineOutcome{}, WarmOutcome: &BaselineOutcome{}}}
				keys = append(keys, k)
			}
		}
	}
	for _, res := range results {
		a := byKey[res.Client+"\x00"+res.Step]
		if a == nil || (res.Phase != "cold" && res.Phase != "warm") {
			continue
		}
		phase := a.row.WarmOutcome
		if res.Phase == "cold" {
			phase = a.row.ColdOutcome
		}
		if !phase.observe(res) {
			continue
		}
		if tr, ok := trace[res.Tag]; ok {
			a.queries = append(a.queries, tr.Queries)
		}
		counters := res.measuredCounters()
		if res.Phase == "cold" {
			if phase.Succeeded == 1 {
				a.row.Cold, a.row.ColdCPU, a.row.ColdRead, a.row.ColdWrite = res.Dur, res.CPU, res.ReadBytes, res.WriteBytes
				a.row.ColdCounters = counters
			}
			continue
		}
		a.warm = append(a.warm, res.Dur)
		if counters&counterCPU != 0 {
			a.cpu = append(a.cpu, res.CPU)
		}
		if counters&counterRead != 0 {
			a.read = append(a.read, res.ReadBytes)
		}
		if counters&counterWrite != 0 {
			a.write = append(a.write, res.WriteBytes)
		}
		a.bytes = append(a.bytes, int64(res.Bytes))
		a.gz = append(a.gz, int64(res.GzipBytes))
		a.wire = append(a.wire, int64(res.WireBytes))
		a.row.Items, a.row.TotalSize = res.Items, res.TotalSize
	}
	out := make([]BaselineRow, 0, len(keys))
	for _, k := range keys {
		a := byKey[k]
		r := a.row
		r.WarmN = len(a.warm)
		r.Status = r.WarmOutcome.Status
		if r.Status == 0 {
			r.Status = r.ColdOutcome.Status
		}
		r.Error = firstReason(r.WarmOutcome.Error, r.ColdOutcome.Error)
		r.Skipped = firstReason(r.WarmOutcome.SkipReason, r.ColdOutcome.SkipReason)
		r.WarmCPUN, r.WarmReadN, r.WarmWriteN = len(a.cpu), len(a.read), len(a.write)
		r.QueryN = len(a.queries)
		r.WarmP50, r.WarmP95 = percentile(a.warm, 0.5), percentile(a.warm, 0.95)
		r.WarmCPU = percentile(a.cpu, 0.5)
		r.WarmRead, r.WarmWrite = median64(a.read), median64(a.write)
		r.Bytes, r.GzipBytes, r.WireBytes = int(median64(a.bytes)), int(median64(a.gz)), int(median64(a.wire))
		r.Queries = median64(a.queries)
		out = append(out, r)
	}
	return out
}

// WriteBaselineReport writes one server's measured replay as markdown.
func WriteBaselineReport(w io.Writer, title string, meta []string, rows []BaselineRow) {
	fmt.Fprintf(w, "# %s\n\n", title)
	for _, m := range meta {
		fmt.Fprintf(w, "- %s\n", m)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Cold is the first request after a restart with the server's files evicted from the page cache. CPU is the server's whole cgroup (user + system) during the request; read and write are block-device bytes (page-cache hits are free; writes are charged at writeback). Bytes are the decompressed body; gzip is that body gzipped at the default level; wire is what the server sent to a client asking for gzip.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "| client | step | cold outcome | warm outcome | items | cold | cold CPU | cold read | warm p50 | warm p95 | warm CPU p50 | bytes | gzip | wire | queries p50 |")
	fmt.Fprintln(w, "|---|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|")
	for _, r := range rows {
		fmt.Fprintf(w, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
			r.Client, strings.ReplaceAll(r.Step, "|", "/"), r.phaseLabel(r.ColdOutcome), r.phaseLabel(r.WarmOutcome),
			r.warmSample(items(r)), r.coldSample(ms(r.Cold)), r.coldSample(r.coldCPU()), r.coldSample(r.coldRead()),
			durationSample(r.WarmP50, r.WarmN), durationSample(r.WarmP95, r.WarmN), r.warmCPU(),
			r.warmSample(kb(int64(r.Bytes))), r.warmSample(kb(int64(r.GzipBytes))), r.warmSample(kb(int64(r.WireBytes))),
			fmt.Sprintf("%s (n=%d)", countSample(r.Queries, r.QueryN), r.QueryN))
	}
}

func (r BaselineRow) phaseLabel(p *BaselineOutcome) string {
	if p == nil {
		return r.legacyMetric(fmt.Sprintf("HTTP %d", r.Status))
	}
	return p.describe(fmt.Sprintf("%d succeeded (HTTP %d)", p.Succeeded, p.Status))
}

func (r BaselineRow) warmSample(value string) string {
	if r.WarmOutcome != nil && r.WarmOutcome.Succeeded == 0 {
		return "–"
	}
	return value
}

func (r BaselineRow) coldSample(value string) string {
	if r.ColdOutcome != nil && r.ColdOutcome.Succeeded == 0 {
		return "–"
	}
	return value
}

// Target is one server's baseline rows under a label, for WriteComparison.
type Target struct {
	Label string
	Rows  []BaselineRow
}

// WriteComparison writes per-step tables comparing targets: latency, CPU
// and response size. Steps are matched by client and step name.
func WriteComparison(w io.Writer, targets []Target, client string) {
	type key struct{ client, step string }
	var order []key
	seen := map[key]bool{}
	index := make([]map[key]BaselineRow, len(targets))
	for i, t := range targets {
		index[i] = map[key]BaselineRow{}
		for _, r := range t.Rows {
			if client != "" && r.Client != client {
				continue
			}
			k := key{r.Client, r.Step}
			index[i][k] = r
			if !seen[k] {
				seen[k] = true
				order = append(order, k)
			}
		}
	}
	header := func(title string) {
		fmt.Fprintf(w, "### %s\n\n| step |", title)
		for _, t := range targets {
			fmt.Fprintf(w, " %s |", t.Label)
		}
		fmt.Fprintf(w, "\n|---|")
		for range targets {
			fmt.Fprint(w, "---:|")
		}
		fmt.Fprintf(w, "\n")
	}
	table := func(title string, f func(BaselineRow) string) {
		header(title)
		for _, k := range order {
			name := k.step
			if client == "" {
				name = k.client + " " + name
			}
			fmt.Fprintf(w, "| %s |", strings.ReplaceAll(name, "|", "/"))
			for i := range targets {
				r, ok := index[i][k]
				if !ok {
					fmt.Fprint(w, " – |")
				} else {
					fmt.Fprintf(w, " %s |", f(r))
				}
			}
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w)
	}
	table("Warm latency, p50 / p95", func(r BaselineRow) string {
		return r.warmMetric(durationSample(r.WarmP50, r.WarmN) + " / " + durationSample(r.WarmP95, r.WarmN))
	})
	table("Cold latency (first request after restart, page cache evicted)", func(r BaselineRow) string { return r.coldMetric(ms(r.Cold)) })
	table("Server CPU per request, warm median / cold", func(r BaselineRow) string {
		return r.warmMetric(r.warmCPU()) + " / " + r.coldMetric(r.coldCPU())
	})
	table("Cold block reads per request", func(r BaselineRow) string { return r.coldMetric(r.coldRead()) })
	table("Response: items (of total) · bytes · gzip", func(r BaselineRow) string {
		return r.warmMetric(items(r) + " · " + kb(int64(r.Bytes)) + " · " + kb(int64(r.GzipBytes)))
	})
}

func (r BaselineRow) warmMetric(value string) string {
	if r.WarmOutcome == nil {
		return r.legacyMetric(value)
	}
	return r.WarmOutcome.describe(value)
}

func (r BaselineRow) coldMetric(value string) string {
	if r.ColdOutcome == nil {
		return r.legacyMetric(value)
	}
	return r.ColdOutcome.describe(value)
}

func (r BaselineRow) legacyMetric(value string) string {
	switch {
	case r.Error != "":
		return "error " + oneLine(r.Error)
	case r.Skipped != "":
		return "skipped " + oneLine(r.Skipped)
	case r.Status < 200 || r.Status >= 300:
		return fmt.Sprintf("HTTP %d", r.Status)
	default:
		return value
	}
}

func (r BaselineRow) warmCPU() string {
	if r.WarmOutcome == nil {
		if r.WarmCPU == 0 {
			return "– (n unknown)"
		}
		return ms(r.WarmCPU) + " (n unknown)"
	}
	return durationSample(r.WarmCPU, r.WarmCPUN)
}

func (r BaselineRow) coldCPU() string {
	if r.ColdCounters&counterCPU == 0 && (r.ColdOutcome != nil || r.ColdCPU == 0) {
		return "–"
	}
	if r.ColdCPU == 0 {
		return "0ms"
	}
	return ms(r.ColdCPU)
}

func (r BaselineRow) coldRead() string {
	if r.ColdCounters&counterRead == 0 && (r.ColdOutcome != nil || r.ColdRead == 0) {
		return "–"
	}
	return kb(r.ColdRead)
}

func items(r BaselineRow) string {
	if r.TotalSize > 0 {
		return fmt.Sprintf("%d/%d", r.Items, r.TotalSize)
	}
	return fmt.Sprint(r.Items)
}

func kb(n int64) string {
	switch {
	case n <= 0:
		return "0"
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 10<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "|", "/")
	if len(s) > 60 {
		s = textclip.Bytes(s, 60) + "…"
	}
	return s
}
