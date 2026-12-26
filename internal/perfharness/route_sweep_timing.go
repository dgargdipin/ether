package perfharness

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"
)

const (
	sweepWarmLimit   = 2 * time.Second
	sweepStuckLimit  = 10 * time.Second // no slow runner takes this long for a warm page
	sweepWarmRepeats = 3
)

func warmRepeatEligible(worker SweepWorker, request sweepRequest, cold, warm sweepMeasurement) bool {
	return worker.ConfirmWarm && warm.sample.ResponseTime > sweepWarmLimit &&
		sweepRepeatableRead(request, warm.response) && warmTimingIssue(cold) == "" && warmTimingIssue(warm) == ""
}

// GET is also used by playback commands, queue operations and token flows.
// Confirm only known browse and search reads. Other routes keep their first
// warm measurement and all of their existing checks.
func sweepRepeatableRead(request sweepRequest, response Result) bool {
	if request.key.Method != http.MethodGet && request.key.Method != http.MethodHead {
		return false
	}
	if request.step.Body != "" || request.step.Stream != 0 || request.step.Export ||
		request.step.ColdHome || request.step.ColdLineup {
		return false
	}
	path, _, _ := strings.Cut(request.registration(response).Pattern, "?")
	switch request.key.Surface {
	case "plex":
		switch path {
		case "/hubs", "/hubs/promoted", "/hubs/search", "/hubs/search/voice",
			"/hubs/sections/{section}", "/hubs/sections/{section}/promoted",
			"/library/search", "/search", "/library/all", "/library/sections",
			"/library/metadata/{key}", "/library/metadata/{key}/children", "/library/metadata/{key}/allLeaves":
			return true
		case "/library/sections/{section}/{sub}", "/library/sections/{section}/{sub}/{key}":
			// The same serving registration also accepts refresh and other actions.
			relative, _, _ := strings.Cut(request.step.Path, "?")
			parts := strings.Split(strings.TrimPrefix(relative, "/"), "/")
			return len(parts) >= 4 && slices.Contains([]string{"all", "allLeaves", "genre", "year", "decade", "studio", "collections", "search"}, parts[3])
		}
	case "emby", "jellyfin":
		switch strings.TrimPrefix(path, "/"+request.key.Surface) {
		case "/Movies/Recommendations", "/Shows/Recommendations":
			// The sweep's default view is native. A scoped plugin can serve
			// rows while its publication is pending without a wire marker.
			_, query, _ := strings.Cut(response.sweepTarget, "?")
			params, err := url.ParseQuery(query)
			if err != nil {
				return false
			}
			for name := range params {
				if strings.EqualFold(name, "parentId") {
					return false
				}
			}
			return true
		case "/Search/Hints", "/Items",
			"/Genres", "/Studios", "/Items/Latest", "/Shows/NextUp", "/UserViews":
			return true
		}
		userPath, ok := strings.CutPrefix(path, "/"+request.key.Surface+"/Users/")
		_, browse, hasPath := strings.Cut(userPath, "/")
		return ok && hasPath && slices.Contains([]string{"Items", "Items/Latest", "Items/Resume", "Views"}, browse)
	}
	// Vela bootstrap and row feeds can serve unfinished HTTP 200 bodies
	// without a partial header. Keep their original timing verdict.
	return false
}

func warmTimingIssue(m sweepMeasurement) string {
	s := m.sample
	if s.Issue != "" {
		return s.Issue
	}
	if m.response.partialHome {
		return "partial Home response"
	}
	if m.response.sweepNoStore || m.response.retryAfter || s.Status == http.StatusPartialContent {
		return "response could not be confirmed complete"
	}
	if s.Skip != "" || !sweepHasResponse(s) || s.Status < 200 || s.Status >= 300 ||
		m.response.BodySHA == "" || s.ResponseTime <= 0 {
		return "missing a complete successful response"
	}
	if m.unsettled || s.Trace.Unsettled || s.Trace.Tag == "" {
		return "missing a settled database trace"
	}
	if s.Trace.Writes != 0 || s.Trace.WriteTransactions != 0 || s.Work.PendingStreamClaim {
		return "request performed writes or reserved a playback slot"
	}
	return ""
}

func matchingWarmAnswer(original, repeated sweepMeasurement) bool {
	a, b := original.sample, repeated.sample
	return a.Status == b.Status && original.response.Route == repeated.response.Route &&
		original.response.sweepTarget == repeated.response.sweepTarget &&
		a.OutputRows == b.OutputRows && reflect.DeepEqual(a.OrderedPage, b.OrderedPage) &&
		reflect.DeepEqual(a.SectionHubs, b.SectionHubs)
}

// Each time measurement gets the same first warm visit to a newly restored
// App. Repeated visits to the original App could turn a first-warm regression
// into a faster measurement solely by filling another layer of its cache.
func (r *Runner) repeatSweepWarm(ctx context.Context, worker SweepWorker, viewer Viewer, request sweepRequest, originalCold sweepMeasurement) (sweepMeasurement, string) {
	s, missing, pathOK, err := r.prepareSweepRequest(ctx, worker, viewer, request, true)
	if err != nil {
		return sweepMeasurement{}, "restoring the warm request fixture: " + err.Error()
	}
	if !pathOK {
		return sweepMeasurement{}, "missing fixture parameter " + missing
	}
	cold := r.measureSweepRequest(ctx, worker, request, s, "cold")
	if issue := warmTimingIssue(cold); issue != "" {
		return sweepMeasurement{}, "cold prime: " + issue
	}
	if !matchingWarmAnswer(originalCold, cold) {
		return sweepMeasurement{}, "cold prime returned a different response shape"
	}
	return r.measureSweepRequest(ctx, worker, request, s, "warm"), ""
}

func confirmWarmTiming(sample *SweepSample, original sweepMeasurement, repeat func() (sweepMeasurement, string)) {
	for attempt := 1; attempt <= sweepWarmRepeats; attempt++ {
		measured, issue := repeat()
		if measured.sample.ResponseTime > 0 {
			sample.WarmRepeats = append(sample.WarmRepeats, measured.sample.ResponseTime)
		}
		if issue == "" {
			issue = warmTimingIssue(measured)
			if issue == "" && !matchingWarmAnswer(original, measured) {
				issue = "returned a different response shape"
			}
		}
		if issue != "" {
			sample.WarmRepeatIssue = fmt.Sprintf("warm timing repeat %d: %s", attempt, issue)
			return
		}
	}
}

func (sample SweepSample) warmRepeatMedian() (time.Duration, bool) {
	if sample.Issue != "" || sample.WarmRepeatIssue != "" || len(sample.WarmRepeats) != sweepWarmRepeats {
		return 0, false
	}
	times := [sweepWarmRepeats]time.Duration{}
	copy(times[:], sample.WarmRepeats)
	slices.Sort(times[:])
	return times[1], times[0] > 0
}

func (sample SweepSample) warmResponseTime() time.Duration {
	if median, ok := sample.warmRepeatMedian(); ok {
		return median
	}
	return sample.ResponseTime
}

func writeSweepWarmRepeats(w io.Writer, scale string, sample SweepSample) {
	if len(sample.WarmRepeats) == 0 && sample.WarmRepeatIssue == "" {
		return
	}
	times := make([]string, 0, len(sample.WarmRepeats))
	for _, elapsed := range sample.WarmRepeats {
		times = append(times, elapsed.String())
	}
	median, _ := sample.warmRepeatMedian()
	fmt.Fprintf(w, "  %s warm timing confirmation | original %s | repeats [%s] | median %s\n",
		scale, sweepResponseTime(sample.ResponseTime), strings.Join(times, ", "), sweepResponseTime(median))
}
