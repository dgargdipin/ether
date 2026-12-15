// conformdiff records and compares protocol responses and checks offline reference drift.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	pmsconform "github.com/braedonsaunders/ether/internal/conform"
	"github.com/braedonsaunders/ether/internal/conform/mediabrowser"
	conformplex "github.com/braedonsaunders/ether/internal/conform/plex"
	"github.com/braedonsaunders/ether/internal/conform/silo"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}
func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: conformdiff record|compare|live|drift|proxy|decisions-from-capture [flags]")
	}
	cmd := args[0]
	if cmd == "drift" {
		return drift(args[1:])
	}
	if cmd == "proxy" {
		return proxyCommand(args[1:])
	}
	if cmd == "fixtures-from-capture" {
		return fixturesFromCapture(args[1:])
	}
	if cmd == "profile-from-capture" {
		return profileFromCapture(args[1:])
	}
	if cmd == "routes" {
		return routes(args[1:])
	}
	if cmd == "validate" {
		return validateFixture(args[1:])
	}
	if cmd == "decisions-from-capture" {
		return decisionsFromCapture(args[1:])
	}
	f := flag.NewFlagSet(cmd, flag.ContinueOnError)
	ref := f.String("reference", "", "reference server URL")
	fixtures := f.String("fixtures", "", "recorded reference fixture directory")
	protocol := f.String("protocol", "plex", "plex|jellyfin|emby|silo")
	profileDir := f.String("profiles", "", "profile directory")
	refToken := f.String("reference-token", os.Getenv("CONFORM_REFERENCE_TOKEN"), "reference credential")
	targetToken := f.String("target-token", os.Getenv("CONFORM_TARGET_TOKEN"), "target credential")
	refVars := f.String("reference-vars", "", "JSON file containing reference template variables")
	targetVars := f.String("target-vars", "", "JSON file containing target template variables")
	refServer := f.String("reference-server", "", "live reference PMS URL")
	target := f.String("target", "", "target PMS URL")
	server := f.String("server", "", "PMS URL to record")
	token := f.String("token", "", "PMS access token")
	out := f.String("out", "", "output fixture directory")
	client := f.String("client", "all", "web|ios|appletv|all")
	format := f.String("format", "text", "text|json")
	summary := f.Bool("summary", false, "print per-endpoint missing/extra/type differences and a count table")
	values := f.Bool("values", false, "include informational value differences")
	timeout := f.Duration("timeout", 90*time.Second, "per-request timeout")
	concurrency := f.Int("concurrency", 2, "maximum concurrent requests")
	only := f.String("only", "", "only requests whose path contains this substring (record keeps the saved discovery IDs)")
	ignore := f.String("ignore", "", "drop differences whose schema path matches this regexp (known data gaps)")
	if e := f.Parse(args[1:]); e != nil {
		return e
	}
	if *timeout <= 0 || *concurrency < 1 {
		return fmt.Errorf("--timeout and --concurrency must be positive")
	}
	var p pmsconform.Protocol
	if *protocol == "plex" {
		p = conformplex.Protocol{}
	} else {
		dir := *profileDir
		if dir == "" {
			dir = filepath.Join("internal", "conform", "profiles", *protocol)
		}
		var e error
		if *protocol == "silo" {
			p, e = silo.Load(dir)
		} else {
			p, e = mediabrowser.Load(*protocol, dir)
		}
		if e != nil {
			return e
		}
	}
	if *client != "all" && *client != "" {
		for _, name := range strings.Split(*client, ",") {
			if _, ok := p.Clients()[name]; !ok {
				return fmt.Errorf("unknown client %q", name)
			}
		}
	}
	if *protocol != "plex" {
		*concurrency = 1
	}
	if *out == "" {
		*out = filepath.Join("testdata", "conform", *protocol)
	}
	if *fixtures == "" {
		*fixtures = *out
	}
	if *refToken == "" {
		*refToken = *token
	}
	if *targetToken == "" {
		*targetToken = *token
	}
	referenceVars, err := readVariables(*refVars)
	if err != nil {
		return err
	}
	targetVariables, err := readVariables(*targetVars)
	if err != nil {
		return err
	}
	if mb, ok := p.(*mediabrowser.Protocol); ok && *protocol == "jellyfin" && (cmd == "compare" || cmd == "live" || cmd == "record") {
		for _, profile := range profiles(p, *client) {
			if err := mb.LoadCapturedBindings(*fixtures, profile); err != nil {
				return err
			}
		}
	}
	var report pmsconform.Report
	switch cmd {
	case "defects":
		if *protocol != "emby" || *ref == "" {
			return fmt.Errorf("defects requires -protocol emby and -reference URL")
		}
		return checkDefects(p, referenceVars, *ref, *refToken, *client, *timeout, *concurrency)
	case "record":
		if *server == "" {
			*server = *ref
		}
		if *server == "" {
			return fmt.Errorf("record requires --server")
		}
		report, err = record(p, referenceVars, *server, *refToken, *out, *client, *only, *timeout, *concurrency)
	case "compare":
		if *target == "" {
			return fmt.Errorf("compare requires --target")
		}
		report, err = compare(p, targetVariables, *fixtures, *target, *targetToken, *client, *only, *timeout, *concurrency)
	case "live":
		if *refServer == "" {
			*refServer = *ref
		}
		if *refServer == "" || *target == "" {
			return fmt.Errorf("live requires --reference-server and --target")
		}
		tmp, e := os.MkdirTemp("", "conformdiff-reference-")
		if e != nil {
			return e
		}
		defer os.RemoveAll(tmp)
		report, err = record(p, referenceVars, *refServer, *refToken, tmp, *client, *only, *timeout, *concurrency)
		if err == nil {
			var targetReport pmsconform.Report
			targetReport, err = compare(p, targetVariables, tmp, *target, *targetToken, *client, *only, *timeout, *concurrency)
			if err == nil {
				// The temporary live recording has its own generated manifest;
				// reviewed field exceptions come from the checked-in corpus.
				var rules map[string]string
				rules, err = loadNotApplicable(*fixtures)
				if err == nil {
					for _, endpoint := range targetReport.Endpoints {
						applyNotApplicable(&targetReport, endpoint, rules)
					}
				}
			}
			report = mergeReports(report, targetReport)
		}
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil && !errors.Is(err, errNoExecution) {
		return err
	}
	runErr := err
	ignorePatterns := append([]string(nil), p.IgnorePaths()...)
	if *ignore != "" {
		ignorePatterns = append(ignorePatterns, *ignore)
	}
	for _, pattern := range ignorePatterns {
		re, e := regexp.Compile(pattern)
		if e != nil {
			return fmt.Errorf("--ignore: %w", e)
		}
		report = filterReport(report, re)
	}
	emit(os.Stdout, report, *format, *summary, *values)
	if runErr != nil {
		return runErr
	}
	if n := report.Blocking(); n > 0 {
		return fmt.Errorf("report contains %d errors or blocking differences", n)
	}
	return nil
}

// filterReport drops schema differences whose path matches re (request
// errors, status and header differences are always kept).
func filterReport(r pmsconform.Report, re *regexp.Regexp) pmsconform.Report {
	kept := r.Differences[:0:0]
	for _, d := range r.Differences {
		switch d.Kind {
		case pmsconform.KindMissing, pmsconform.KindExtra, pmsconform.KindType, pmsconform.KindValue:
			if re.MatchString(d.Path) {
				continue
			}
		}
		kept = append(kept, d)
	}
	r.Differences = kept
	return r
}

func profiles(p pmsconform.Protocol, sel string) []string {
	if sel == "all" || sel == "" {
		names := make([]string, 0, len(p.Clients()))
		for name := range p.Clients() {
			names = append(names, name)
		}
		sort.Strings(names)
		return names
	}
	return strings.Split(sel, ",")
}

// corpus is the probe corpus, optionally narrowed to paths containing only.
func corpus(p pmsconform.Protocol, profile, only string) []pmsconform.Request {
	all := p.Corpus(profile)
	if only == "" {
		return all
	}
	var out []pmsconform.Request
	for _, r := range all {
		if strings.Contains(r.Path, only) {
			out = append(out, r)
		}
	}
	return out
}

var errNoExecution = errors.New("no requests were run")

type probeJob struct {
	req      pmsconform.Request
	json     bool
	filename string
}

type profilePlan struct {
	profile string
	jobs    []probeJob
}

// planRun checks names across the full profile before a partial run can
// overwrite a fixture belonging to a request outside the filter.
func planRun(p pmsconform.Protocol, sel, only string, report *pmsconform.Report) ([]profilePlan, error) {
	var plan []profilePlan
	formats := p.Formats()
	seenProfiles := map[string]bool{}
	for _, profile := range profiles(p, sel) {
		if seenProfiles[profile] {
			continue
		}
		seenProfiles[profile] = true
		jobs := profilePlan{profile: profile}
		names := map[string]probeJob{}
		for _, req := range p.Corpus(profile) {
			selected := strings.Contains(req.Path, only)
			for _, jsonMode := range formats {
				if req.FixtureOnly {
					if selected {
						report.Skipped = append(report.Skipped, pmsconform.SkippedRequest{
							Client: profile, Format: formatName(jsonMode), Endpoint: req.Path,
							Reason: "saved response only",
						})
					}
				}
				name := p.FixtureName(profile, req, jsonMode)
				job := probeJob{req, jsonMode, name}
				key := strings.ToLower(name)
				if prev, exists := names[key]; exists &&
					((!prev.req.FixtureOnly && strings.Contains(prev.req.Path, only)) || (!req.FixtureOnly && selected)) {
					return nil, fmt.Errorf("requests %s %s and %s %s share fixture %q for %s",
						prev.req.Method, prev.req.Path, req.Method, req.Path, name, profile)
				}
				names[key] = job
				if selected && !req.FixtureOnly {
					jobs.jobs = append(jobs.jobs, job)
				}
			}
		}
		if len(jobs.jobs) > 0 {
			plan = append(plan, jobs)
		}
	}
	if len(plan) == 0 {
		return nil, fmt.Errorf("%w for client %q and filter %q", errNoExecution, sel, only)
	}
	return plan, nil
}

type probeResult struct {
	report  pmsconform.Report
	trimmed bool
}

// runJobs preserves plan order in the results, including for serial flows
// whose requests use identifiers learned from earlier responses.
func runJobs(jobs []probeJob, concurrency int, run func(probeJob) probeResult) []probeResult {
	results := make([]probeResult, len(jobs))
	queue := make(chan int)
	var workers sync.WaitGroup
	for i := 0; i < min(concurrency, len(jobs)); i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range queue {
				results[index] = run(jobs[index])
			}
		}()
	}
	for i := range jobs {
		queue <- i
	}
	close(queue)
	workers.Wait()
	return results
}

func jobError(profile string, job probeJob, err error) probeResult {
	d := pmsconform.Difference{
		Client: profile, Format: formatName(job.json), Endpoint: job.req.Path,
		Path:      profile + " " + job.req.Method + " " + job.req.Path,
		RequestID: job.filename, Kind: pmsconform.KindRequestError, Reference: string(pmsconform.Redact([]byte(err.Error()))), Blocking: true,
	}
	fmt.Fprintf(os.Stderr, "ERROR %s %s: %v\n", d.Format, d.Path, d.Reference)
	return probeResult{report: pmsconform.Report{Differences: []pmsconform.Difference{d}}}
}

func record(p pmsconform.Protocol, variables map[string]string, base, token, out, sel, only string, timeout time.Duration, concurrency int) (pmsconform.Report, error) {
	if _, ok := p.(pmsconform.ResponseObserver); ok {
		concurrency = 1
	}
	client := &http.Client{Timeout: timeout}
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	defer cancel()
	report := pmsconform.Report{}
	plan, err := planRun(p, sel, only, &report)
	if err != nil {
		return report, err
	}
	var attempted, saved, trimmed []recordedRequest
	for _, entry := range plan {
		profile := entry.profile
		// A partial recording reuses the saved IDs so the new fixtures
		// describe the same items as the rest of the set. Captured Jellyfin
		// clients still discover, because each request is bound to the
		// current server before it is fetched.
		ids, e := loadDiscovery(out, profile)
		if only == "" || e != nil || strings.HasPrefix(profile, "infuse-") || strings.Contains(profile, "jellyfin") {
			ids = p.Discover(ctx, client, base, token, profile, withRunDevice(nil, variables))
			for _, w := range ids.Warnings {
				report.Discovery = append(report.Discovery, profile+": "+w)
			}
			// An empty rediscovery must not replace a saved id map.
			if len(ids.Values) > 0 || e != nil {
				if e := saveDiscovery(out, profile, ids); e != nil {
					return report, e
				}
			}
		}
		for k, v := range variables {
			ids.Values[k] = v
		}
		results := runJobs(entry.jobs, concurrency, func(j probeJob) probeResult {
			resp, err := p.Fetch(ctx, client, base, token, j.req, profile, ids.Values, j.json)
			if err != nil {
				return jobError(profile, j, err)
			}
			if observer, ok := p.(pmsconform.ResponseObserver); ok {
				observer.Observe(j.req, resp, ids.Values)
			}
			trimmed, err := pmsconform.SaveFixtureTrimmed(filepath.Join(out, profile), j.filename, scrubSecrets(p.Redact(resp), ids.Values, token))
			if err != nil {
				return jobError(profile, j, fmt.Errorf("save fixture: %w", err))
			}
			return probeResult{trimmed: trimmed > 0}
		})
		for i, result := range results {
			report = mergeReports(report, result.report)
			job := entry.jobs[i]
			key := recordedRequest{profile, formatName(job.json), job.req.Method, job.req.Path, job.filename}
			attempted = append(attempted, key)
			if len(result.report.Differences) == 0 {
				saved = append(saved, key)
			}
			if result.trimmed {
				trimmed = append(trimmed, key)
			}
		}
	}
	if e := writeManifest(out, report, attempted, saved, trimmed); e != nil {
		return report, e
	}
	for _, key := range trimmed {
		report.Discovery = append(report.Discovery, fmt.Sprintf("%s %s %s saved with the first %d entries in each list", key.Client, key.Format, key.Endpoint, pmsconform.FixtureListLimit))
	}
	return report, nil
}
func compare(p pmsconform.Protocol, variables map[string]string, dir, base, token, sel, only string, timeout time.Duration, concurrency int) (pmsconform.Report, error) {
	notApplicable, err := loadNotApplicable(dir)
	if err != nil {
		return pmsconform.Report{}, err
	}
	if _, ok := p.(pmsconform.ResponseObserver); ok {
		concurrency = 1
	}
	client := &http.Client{Timeout: timeout}
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	defer cancel()
	out := pmsconform.Report{}
	requestOnlyProfiles, _ := p.(interface{ RequestOnly(string) bool })
	plan, err := planRun(p, sel, only, &out)
	if err != nil {
		return out, err
	}
	out.Discovery = append(out.Discovery, fmt.Sprintf("Listing comparisons use up to %d entries per list", pmsconform.FixtureListLimit))
	for _, entry := range plan {
		profile := entry.profile
		requestOnly := requestOnlyProfiles != nil && requestOnlyProfiles.RequestOnly(profile)
		refIDs, e := loadDiscovery(dir, profile)
		if e != nil {
			refIDs = pmsconform.DiscoveredIDs{Values: map[string]string{}, Warnings: []string{"reference discovery unavailable; fallback IDs may be used"}}
		}
		targetIDs := p.Discover(ctx, client, base, token, profile, withRunDevice(&refIDs, variables))
		for k, v := range variables {
			targetIDs.Values[k] = v
		}
		for _, w := range refIDs.Warnings {
			out.Discovery = append(out.Discovery, profile+" reference: "+w)
		}
		for _, w := range targetIDs.Warnings {
			out.Discovery = append(out.Discovery, profile+" target: "+w)
		}
		results := runJobs(entry.jobs, concurrency, func(j probeJob) probeResult {
			a, err := pmsconform.LoadFixture(filepath.Join(dir, profile, j.filename+".json"))
			statusOnly := requestOnly && j.req.ExpectedStatus > 0 && errors.Is(err, os.ErrNotExist)
			if err != nil && !statusOnly {
				return jobError(profile, j, fmt.Errorf("load fixture: %w", err))
			}
			b, err := p.Fetch(ctx, client, base, token, j.req, profile, targetIDs.Values, j.json)
			if err != nil {
				return jobError(profile, j, err)
			}
			if observer, ok := p.(pmsconform.ResponseObserver); ok {
				observer.Observe(j.req, b, targetIDs.Values)
			}
			var result probeResult
			if statusOnly {
				if b.Status != j.req.ExpectedStatus {
					result = jobError(profile, j, fmt.Errorf("expected status %d, got %d", j.req.ExpectedStatus, b.Status))
				}
			} else {
				result.report = compareRedacted(p, j.req, a, b, targetIDs.Values, token).WithRequest(profile, formatName(j.json), j.req.Path)
				for i, line := range result.report.Discovery {
					result.report.Discovery[i] = profile + " " + formatName(j.json) + " " + line
				}
				applyNotApplicable(&result.report, j.req.Path, notApplicable)
			}
			result.report.Endpoints = []string{j.req.Path}
			return result
		})
		for _, result := range results {
			out = mergeReports(out, result.report)
		}
	}
	return out, nil
}

func applyNotApplicable(report *pmsconform.Report, endpoint string, rules map[string]string) {
	for index := range report.Differences {
		d := &report.Differences[index]
		if d.Kind != pmsconform.KindMissing || d.Endpoint != endpoint {
			continue
		}
		if reason, ok := rules[endpoint+"\x00"+d.Path]; ok {
			d.Blocking = false
			d.Reason = reason
		}
	}
}

// loadNotApplicable accepts only explicit reviewed endpoint/field pairs. A
// missing field without both a reason and a client audit remains blocking.
func loadNotApplicable(dir string) (map[string]string, error) {
	result := map[string]string{}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if os.IsNotExist(err) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	var manifest struct {
		NotApplicable []struct{ Endpoint, Path, Reason, ClientAudit string } `json:"notApplicable"`
	}
	if err = json.Unmarshal(raw, &manifest); err != nil {
		return nil, err
	}
	for _, rule := range manifest.NotApplicable {
		if rule.Endpoint == "" || rule.Path == "" || rule.Reason == "" || rule.ClientAudit == "" {
			return nil, fmt.Errorf("incomplete not-applicable manifest entry")
		}
		key := rule.Endpoint + "\x00" + rule.Path
		if _, exists := result[key]; exists {
			return nil, fmt.Errorf("duplicate not-applicable manifest entry")
		}
		result[key] = rule.Reason
	}
	return result, nil
}

// Binary range validation needs the exact structural headers. Compare those
// before redaction, then scrub the resulting report before it can be emitted.
// A short run-specific identifier must not turn "video/mp2t" or a byte range
// into invalid syntax.
func compareRedacted(p pmsconform.Protocol, request pmsconform.Request, reference, target pmsconform.Response, vars map[string]string, token string) pmsconform.Report {
	clean := scrubSecrets(p.Redact(target), vars, token)
	playlist := bytes.HasPrefix(bytes.TrimSpace(target.Body), []byte("#EXTM3U"))
	if target.Kind == "binary-range" || playlist {
		if clean.Headers == nil {
			clean.Headers = http.Header{}
		}
		for _, name := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Cache-Control"} {
			clean.Headers.Del(name)
			for _, value := range target.Headers.Values(name) {
				clean.Headers.Add(name, value)
			}
		}
	}
	if playlist {
		clean.Body = target.Body
	}
	// Apply the fixture writer's sample to both bodies. The response's
	// count fields and headers still describe the original listing.
	sampled := reference.Sampled
	if body, trimmed := pmsconform.TrimBody(reference.Body); trimmed {
		reference.Body, sampled = body, true
	}
	if body, trimmed := pmsconform.TrimBody(clean.Body); trimmed {
		clean.Body, sampled = body, true
	}
	var report pmsconform.Report
	if contextual, ok := p.(pmsconform.RequestComparer); ok {
		report = contextual.CompareRequest(request, reference, clean)
	} else {
		report = p.Compare(reference, clean)
	}
	if target.Kind == "binary-range" || playlist {
		raw, err := json.Marshal(report)
		if err != nil {
			return pmsconform.Report{Differences: []pmsconform.Difference{{Path: "$report", Kind: pmsconform.KindRequestError, Blocking: true}}}
		}
		redacted := scrubSecrets(pmsconform.Response{Body: raw}, vars, token)
		if json.Unmarshal(redacted.Body, &report) != nil {
			return pmsconform.Report{Differences: []pmsconform.Difference{{Path: "$report", Kind: pmsconform.KindRequestError, Blocking: true}}}
		}
	}
	if sampled {
		report.Discovery = append(report.Discovery, fmt.Sprintf("%s compared using the first %d entries in each list", request.Path, pmsconform.FixtureListLimit))
	}
	return report
}

func formatName(jsonMode bool) string {
	if jsonMode {
		return "json"
	}
	return "xml"
}

// withRunDevice supplies this run's device claim to discovery. It does not copy
// item aliases into ownership. An empty device leaves align unchanged.
func withRunDevice(align *pmsconform.DiscoveredIDs, variables map[string]string) *pmsconform.DiscoveredIDs {
	deviceID := ""
	if variables != nil {
		deviceID = variables["device_id"]
	}
	if deviceID == "" {
		return align
	}
	values := map[string]string{}
	if align != nil {
		for k, v := range align.Values {
			values[k] = v
		}
	}
	values["device_id"] = deviceID
	return &pmsconform.DiscoveredIDs{Values: values}
}
func mergeReports(a, b pmsconform.Report) pmsconform.Report {
	a.Differences = append(a.Differences, b.Differences...)
	a.Discovery = append(a.Discovery, b.Discovery...)
	a.ReferenceDefects = append(a.ReferenceDefects, b.ReferenceDefects...)
	for _, endpoint := range b.Endpoints {
		if !slices.Contains(a.Endpoints, endpoint) {
			a.Endpoints = append(a.Endpoints, endpoint)
		}
	}
	for _, skipped := range b.Skipped {
		if !slices.Contains(a.Skipped, skipped) {
			a.Skipped = append(a.Skipped, skipped)
		}
	}
	return a
}
func emit(w io.Writer, r pmsconform.Report, format string, summary, values bool) {
	if format == "json" {
		var v any = r
		if summary {
			v = struct {
				Discovery        []string                     `json:"discovery,omitempty"`
				ReferenceDefects []pmsconform.ReferenceDefect `json:"reference_defects,omitempty"`
				Endpoints        []pmsconform.EndpointSummary `json:"endpoints"`
				Skipped          []pmsconform.SkippedRequest  `json:"skipped,omitempty"`
			}{r.Discovery, r.ReferenceDefects, pmsconform.Summarize(r), r.Skipped}
		}
		b, _ := json.MarshalIndent(v, "", "  ")
		fmt.Fprintln(w, string(b))
		return
	}
	if summary {
		pmsconform.WriteSummary(w, r, values)
		return
	}
	pmsconform.WriteText(w, r, values)
}

type recordedRequest struct {
	Client    string `json:"client"`
	Format    string `json:"format"`
	Method    string `json:"method"`
	Endpoint  string `json:"endpoint"`
	RequestID string `json:"requestId"`
}

func writeManifest(dir string, r pmsconform.Report, attempted, saved, trimmed []recordedRequest) error {
	if e := os.MkdirAll(dir, 0755); e != nil {
		return e
	}
	path := filepath.Join(dir, "manifest.json")
	data := map[string]json.RawMessage{}
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &data); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if data == nil {
		data = map[string]json.RawMessage{}
	}
	var old struct {
		Trimmed   []json.RawMessage       `json:"trimmedResponses"`
		Discovery []string                `json:"discoveryWarnings"`
		Errors    []pmsconform.Difference `json:"requestErrors"`
	}
	for name, target := range map[string]any{
		"trimmedResponses": &old.Trimmed, "discoveryWarnings": &old.Discovery, "requestErrors": &old.Errors,
	} {
		if raw, ok := data[name]; ok {
			if err := json.Unmarshal(raw, target); err != nil {
				return fmt.Errorf("read manifest %s: %w", name, err)
			}
		}
	}

	notices := make([]json.RawMessage, 0, len(old.Trimmed)+len(trimmed))
	for _, raw := range old.Trimmed {
		var key recordedRequest
		var legacy string
		switch {
		case json.Unmarshal(raw, &key) == nil && key.RequestID != "":
			if slices.Contains(saved, key) {
				continue
			}
		case json.Unmarshal(raw, &legacy) == nil:
			// Old notices lack method and format. A recording attempts
			// every format of the selected path.
			if slices.ContainsFunc(saved, func(job recordedRequest) bool {
				return legacy == fmt.Sprintf("%s %s trimmed to first 50 entries", job.Client, job.Endpoint)
			}) {
				continue
			}
		}
		notices = append(notices, raw)
	}
	for _, key := range trimmed {
		raw, err := json.Marshal(key)
		if err != nil {
			return err
		}
		notices = append(notices, raw)
	}

	var failures []pmsconform.Difference
	for _, failure := range old.Errors {
		if slices.ContainsFunc(attempted, func(job recordedRequest) bool {
			if job.Client != failure.Client || job.Endpoint != failure.Endpoint {
				return false
			}
			if failure.RequestID != "" {
				return failure.Format == job.Format && failure.RequestID == job.RequestID
			}
			return (failure.Format == "" || failure.Format == job.Format) &&
				failure.Path == job.Client+" "+job.Method+" "+job.Endpoint
		}) {
			continue
		}
		failures = append(failures, failure)
	}
	failures = append(failures, r.Differences...)
	discovery := old.Discovery
	for _, line := range r.Discovery {
		if !slices.Contains(discovery, line) {
			discovery = append(discovery, line)
		}
	}
	counts := map[string]int{}
	profileDirs, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, d := range profileDirs {
		if !d.IsDir() {
			continue
		}
		profile := d.Name()
		entries, err := os.ReadDir(filepath.Join(dir, profile))
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") && !strings.HasPrefix(entry.Name(), "_") {
				counts[profile]++
			}
		}
	}
	if _, ok := data["fixturePolicy"]; !ok {
		data["fixturePolicy"], _ = json.Marshal(fmt.Sprintf("Response listings are trimmed to the first %d entries per repeated container child.", pmsconform.FixtureListLimit))
	}
	for name, value := range map[string]any{
		"trimmedResponses": notices, "fixtureCounts": counts, "discoveryWarnings": discovery, "requestErrors": failures,
	} {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		data[name] = raw
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if e := enc.Encode(data); e != nil {
		return e
	}
	return os.WriteFile(path, buf.Bytes(), 0644)
}
func saveDiscovery(dir, profile string, ids pmsconform.DiscoveredIDs) error {
	if e := os.MkdirAll(filepath.Join(dir, profile), 0755); e != nil {
		return e
	}
	b, e := json.MarshalIndent(ids, "", "  ")
	if e != nil {
		return e
	}
	return os.WriteFile(filepath.Join(dir, profile, "_discovery.json"), b, 0644)
}
func loadDiscovery(dir, profile string) (pmsconform.DiscoveredIDs, error) {
	b, e := os.ReadFile(filepath.Join(dir, profile, "_discovery.json"))
	if e != nil {
		return pmsconform.DiscoveredIDs{}, e
	}
	var d pmsconform.DiscoveredIDs
	e = json.Unmarshal(b, &d)
	return d, e
}

// readVariables keeps supplied template values out of the saved discovery file.
func readVariables(path string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var v map[string]string
	if err = json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("variables: %w", err)
	}
	return v, nil
}

func scrubSecrets(r pmsconform.Response, variables map[string]string, token string) pmsconform.Response {
	secrets := []string{token}
	for _, key := range []string{"username", "password", "access_token", "server_id", "device_id", "user_id", "profile_id", "installation_id", "play_session_id", "session_id", "stop_id", "playback_attempt_id", "playback_attempt_id_direct", "playback_attempt_id_transcode", "stream_url", "segment_url", "stream_token", "quick_connect_secret"} {
		secrets = append(secrets, variables[key])
	}
	return pmsconform.RedactSecrets(r, secrets...)
}
