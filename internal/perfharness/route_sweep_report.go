package perfharness

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/textclip"
)

const (
	sweepWriteVerdict    = "write on read"
	maxSweepFingerprints = 25
	maxSweepSQLBytes     = 300
)

var sweepReportCredentials = regexp.MustCompile(`(?i)((?:X-Plex-Token|X-Emby-Token|api_key|apikey|access_token|token|password)=)[^&|[:space:]]+`)

// RedactSweepReportText removes credentials from request and scenario text.
func RedactSweepReportText(s string) string {
	return sweepReportCredentials.ReplaceAllString(s, "${1}REDACTED")
}

// SweepFailure is the JSON record for one failing request and cache state.
type SweepFailure struct {
	Surface            string                 `json:"surface"`
	Client             string                 `json:"client"`
	Request            string                 `json:"request"`
	Scenario           string                 `json:"scenario"`
	Cache              string                 `json:"cache"`
	Variant            string                 `json:"variant,omitempty"`
	Verdicts           []string               `json:"verdicts"`
	FingerprintDiffs   []sweepFingerprintDiff `json:"fingerprint_diffs"`
	WriteTransactions  *sweepScalePair        `json:"write_transactions,omitempty"`
	SmallFailureTiming *sweepFailureTiming    `json:"small_failure,omitempty"`
	LargeFailureTiming *sweepFailureTiming    `json:"large_failure,omitempty"`
	SmallSectionHubs   *sweepSectionEvidence  `json:"small_section_hubs,omitempty"`
	LargeSectionHubs   *sweepSectionEvidence  `json:"large_section_hubs,omitempty"`
	Omitted            int                    `json:"omitted_fingerprints,omitempty"`
	notes              []string
}

type sweepFailureTiming struct {
	Status int                      `json:"status"`
	Reason string                   `json:"reason,omitempty"`
	Phase  string                   `json:"cataloguePhase,omitempty"`
	Phases map[string]time.Duration `json:"cataloguePhases,omitempty"`
}

// SetSweepFailureTiming copies only known diagnostic codes into shard artifacts.
// In particular, a media-error response header can contain an unknown value.
func (trace *TraceRecord) SetSweepFailureTiming(reason, phase string, phases map[string]time.Duration) {
	if trace.Status < 500 {
		return
	}
	timing := &sweepFailureTiming{Status: trace.Status}
	switch reason {
	case "catalogue_busy", "catalogue_deadline", "request_canceled", "request_deadline", "handler_unavailable":
		timing.Reason = reason
	}
	if isSweepTimingPhase(phase) {
		timing.Phase = phase
	}
	for name, duration := range phases {
		if isSweepTimingPhase(name) {
			if timing.Phases == nil {
				timing.Phases = make(map[string]time.Duration)
			}
			timing.Phases[name] = duration
		}
	}
	trace.FailureTiming = timing
}

func isSweepTimingPhase(phase string) bool {
	stage, suffix, failed := strings.Cut(phase, "_failed_")
	if failed {
		switch suffix {
		case "error", "deadline", "canceled", "incomplete", "unavailable", "postgres_query_canceled":
		default:
			return false
		}
	}
	switch stage {
	case "dispatch", "authentication", "admission", "admission_timeout", "handler", "publication_wait", "page_assembly_wait", "page_assembly",
		"latest_candidates", "activity_user_data", "activity_page_facts", "activity_artwork", "activity_render_items",
		"section_hubs_cache_lookup", "section_hubs_cache_validation", "section_hubs_candidate_facts", "section_hubs_continue_watching",
		"section_hubs_discovery", "section_hubs_finalize", "section_hubs_layout", "section_hubs_playlists",
		"section_hubs_recently_added", "section_hubs_response", "section_hubs_revision", "section_hubs_revision_failed",
		"section_hubs_scope", "section_hubs_shelf_preparation", "section_hubs_shelf_render", "section_recommendations",
		"hub_search_candidates", "hub_search_list_details", "hub_search_live_tv", "hub_search_local_join", "hub_search_page_preparation",
		"hub_search_people_join", "hub_search_render", "hub_search_response", "hub_search_scope", "hub_search_selection",
		"hub_search_show_counts", "hub_search_supplements", "hub_search_versions",
		"search_hints_artwork", "search_hints_assembly", "search_hints_catch_up", "search_hints_filters", "search_hints_live",
		"search_hints_people", "search_hints_response", "search_hints_titles", "search_hints_wait_live", "search_hints_wait_people", "search_hints_wait_titles",
		"search_hints_titles_admission", "search_hints_titles_credit_candidates", "search_hints_titles_rank_setup",
		"search_hints_titles_page_rank", "search_hints_titles_frequency_total", "search_hints_titles_exact_total",
		"search_hints_titles_leading_results", "search_hints_titles_title_details", "search_hints_titles_index_candidates",
		"search_hints_titles_discovery_candidates", "search_hints_titles_live_policy":
		return true
	}
	return false
}

type sweepFingerprintDiff struct {
	Fingerprint string          `json:"fingerprint"`
	SQL         string          `json:"sql"`
	Count       *sweepScalePair `json:"count,omitempty"`
	Arguments   *sweepScalePair `json:"arguments,omitempty"`
	ScanRows    *sweepScalePair `json:"scan_rows,omitempty"`
	SortRows    *sweepScalePair `json:"sort_rows,omitempty"`
	ReadSteps   *sweepScalePair `json:"read_steps,omitempty"`
	WriteCalls  *sweepScalePair `json:"write_calls,omitempty"`
	material    bool
}

type sweepScalePair struct {
	Small int64 `json:"small"`
	Large int64 `json:"large"`
}

var sweepSQLLine = strings.NewReplacer("\n", " ", "\r", " ", "\t", " ")

func sweepResponseTime(d time.Duration) string {
	if d <= 0 {
		return "—"
	}
	return d.String()
}

func newSweepFailure(key SweepKey, shape string, issues []string, small, large SweepSample) SweepFailure {
	failure := SweepFailure{
		Surface: key.Surface, Client: RedactSweepReportText(key.Client),
		Request: key.Method + " " + RedactSweepReportText(key.Pattern), Scenario: RedactSweepReportText(shape),
		Cache: key.Phase, Variant: RedactSweepReportText(key.Variant),
		Verdicts: make([]string, 0, len(issues)), FingerprintDiffs: make([]sweepFingerprintDiff, 0),
		SmallFailureTiming: small.Trace.FailureTiming, LargeFailureTiming: large.Trace.FailureTiming,
		SmallSectionHubs: small.SectionHubs, LargeSectionHubs: large.SectionHubs,
	}
	for _, issue := range issues {
		failure.Verdicts = append(failure.Verdicts, RedactSweepReportText(issue))
	}
	write := slices.Contains(issues, sweepWriteVerdict)
	if write && max(small.Trace.WriteTransactions, large.Trace.WriteTransactions) > 0 {
		failure.WriteTransactions = &sweepScalePair{small.Trace.WriteTransactions, large.Trace.WriteTransactions}
	}
	comparable := sweepComparable(small, large)
	if comparable {
		a, b := small.Trace, large.Trace
		for _, metric := range []struct {
			label        string
			small, large int64
		}{
			{"HTTP status", int64(small.Status), int64(large.Status)},
			{"statements", a.Queries, b.Queries},
			{"writes", a.Writes, b.Writes},
			{"write transactions", a.WriteTransactions, b.WriteTransactions},
			{"SQL rows", a.Rows, b.Rows},
			{"estimated scan rows", small.Work.ScanRows, large.Work.ScanRows},
			{"estimated sort rows", small.Work.SortRows, large.Work.SortRows},
			{"read steps", small.Work.ReadSteps, large.Work.ReadSteps},
			{"output rows", small.OutputRows, large.OutputRows},
		} {
			if metric.small != metric.large {
				failure.notes = append(failure.notes, fmt.Sprintf("%s %d/%d", metric.label, metric.small, metric.large))
			}
		}
	}

	// Match by the entire normalized statement before clipping the display.
	budget := routeSweepBudget(key.Phase, small, large)
	fingerprints := make(map[string]struct{}, len(small.Work.Statements)+len(large.Work.Statements))
	for sql := range small.Work.Statements {
		fingerprints[sql] = struct{}{}
	}
	for sql := range large.Work.Statements {
		fingerprints[sql] = struct{}{}
	}
	for sql := range fingerprints {
		s, l := small.Work.Statements[sql], large.Work.Statements[sql]
		var diff sweepFingerprintDiff
		if s.Count != l.Count || (small.Status >= 500 && s.Count > 0) || (large.Status >= 500 && l.Count > 0) {
			diff.Count = &sweepScalePair{s.Count, l.Count}
		}
		if s.Arguments != l.Arguments {
			diff.Arguments = &sweepScalePair{int64(s.Arguments), int64(l.Arguments)}
		}
		if s.ScanRows != l.ScanRows {
			diff.ScanRows = &sweepScalePair{s.ScanRows, l.ScanRows}
		}
		if s.SortRows != l.SortRows {
			diff.SortRows = &sweepScalePair{s.SortRows, l.SortRows}
		}
		if s.ReadSteps != l.ReadSteps {
			diff.ReadSteps = &sweepScalePair{s.ReadSteps, l.ReadSteps}
		}
		if write && (s.Write || l.Write) {
			diff.WriteCalls = &sweepScalePair{s.Count, l.Count}
		}
		if diff == (sweepFingerprintDiff{}) {
			continue
		}
		if comparable {
			count, scan, sort, steps := budget.statementGrowth(s, l)
			diff.material = count || scan || sort || steps
		}
		id := sha256.Sum256([]byte(sql))
		diff.Fingerprint = fmt.Sprintf("%x", id[:12])
		diff.SQL = RedactSweepReportText(sweepSQLLine.Replace(sql))
		if len(diff.SQL) > maxSweepSQLBytes {
			diff.SQL = textclip.Bytes(diff.SQL, maxSweepSQLBytes-3) + "…"
		}
		failure.FingerprintDiffs = append(failure.FingerprintDiffs, diff)
	}
	// Keep write and material evidence ahead of other differences when capped.
	priority := func(d sweepFingerprintDiff) int {
		switch {
		case d.WriteCalls != nil:
			return 0
		case d.material:
			return 1
		case d.ScanRows != nil || d.SortRows != nil || d.ReadSteps != nil:
			return 2
		default:
			return 3
		}
	}
	slices.SortFunc(failure.FingerprintDiffs, func(a, b sweepFingerprintDiff) int {
		return cmp.Or(cmp.Compare(priority(a), priority(b)), cmp.Compare(a.SQL, b.SQL), cmp.Compare(a.Fingerprint, b.Fingerprint))
	})
	if len(failure.FingerprintDiffs) > maxSweepFingerprints {
		failure.Omitted = len(failure.FingerprintDiffs) - maxSweepFingerprints
		failure.FingerprintDiffs = failure.FingerprintDiffs[:maxSweepFingerprints]
	}
	return failure
}

func (failure SweepFailure) writeNotes(w io.Writer) {
	if len(failure.notes) > 0 {
		fmt.Fprintf(w, "  Exact differences (small/large) · %s\n", strings.Join(failure.notes, " · "))
	} else if len(failure.Verdicts) == 0 && len(failure.FingerprintDiffs) > 0 {
		fmt.Fprintln(w, "  Exact differences by statement (small/large)")
	}
	failure.writeStatements(w)
}

func (failure SweepFailure) writeStatements(w io.Writer) {
	for _, side := range []struct {
		label  string
		timing *sweepFailureTiming
	}{{"small", failure.SmallFailureTiming}, {"large", failure.LargeFailureTiming}} {
		if side.timing != nil {
			fmt.Fprintf(w, "  %s HTTP %d | reason %q | catalogue phase %q | catalogue phases %v\n",
				side.label, side.timing.Status, side.timing.Reason, side.timing.Phase, side.timing.Phases)
		}
	}
	for _, diff := range failure.FingerprintDiffs {
		fmt.Fprintf(w, "  SQL %s", diff.Fingerprint)
		for _, metric := range []struct {
			label string
			pair  *sweepScalePair
		}{
			{"calls", diff.Count}, {"different arguments", diff.Arguments}, {"est. scan rows", diff.ScanRows},
			{"est. sort rows", diff.SortRows}, {"read steps", diff.ReadSteps}, {"write calls", diff.WriteCalls},
		} {
			if metric.pair != nil {
				fmt.Fprintf(w, " | %s %d/%d", metric.label, metric.pair.Small, metric.pair.Large)
			}
		}
		fmt.Fprintf(w, " | %s\n", diff.SQL)
	}
	if failure.Omitted > 0 {
		fmt.Fprintf(w, "  +%d more fingerprints\n", failure.Omitted)
	}
	if pair := failure.WriteTransactions; pair != nil {
		fmt.Fprintf(w, "  Write transactions %d/%d\n", pair.Small, pair.Large)
	}
}
