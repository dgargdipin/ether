package resolver

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
)

const (
	chooserAuto              = "auto"
	chooserViewer            = "viewer"
	audioUnverifiedReadiness = "audio_unverified"
	// decisionCandidateCap bounds the support-capture candidate list.
	// The winner and ceiling rejections are kept ahead of the rest.
	decisionCandidateCap = 24
	decisionCeilingCap   = 8
)

// noteChooser records who selected the winner. A pin stays "auto": the
// owner pin is a separate badge. A viewer pick that lost to fallback is
// "auto", because Ether chose the release that played.
func noteChooser(trace *Trace, req core.ResolveRequest) {
	if trace == nil || trace.Winner == "" {
		return
	}
	if req.Prefer != "" && trace.Winner == req.Prefer && trace.Winner != trace.Pinned {
		trace.Chooser = chooserViewer
		for _, c := range trace.Candidates {
			if c.ReleaseID == trace.Winner {
				trace.ChosenVersion = c.Name
				break
			}
		}
		return
	}
	trace.Chooser = chooserAuto
}

// LatestDecision implements core.DecisionTraceSource. It reads the newest
// in-memory trace for the title, then compacts candidates so a large
// search still fits a support capture.
func (s *Service) LatestDecision(key core.RatingKey) (core.DecisionTrace, bool) {
	s.tracesMu.Lock()
	defer s.tracesMu.Unlock()
	for i := len(s.traces) - 1; i >= 0; i-- {
		tr := s.traces[i]
		if tr.TitleKey != key || tr.Winner == "" {
			continue
		}
		return decisionFromTrace(tr), true
	}
	return core.DecisionTrace{}, false
}

func decisionFromTrace(tr Trace) core.DecisionTrace {
	d := core.DecisionTrace{
		QualityFallback: tr.Downgrade,
		Profile:         tr.Profile,
		Chooser:         tr.Chooser,
		ChosenVersion:   tr.ChosenVersion,
		Candidates:      compactDecisionCandidates(tr),
	}
	if tr.Limits != nil {
		d.ClientMaxHeight = tr.Limits.ClientMaxHeight
		d.EffectiveMaxHeight = tr.Limits.effectiveSourceMaxHeight()
		d.AllowHDR = tr.Limits.AllowHDR
		d.AllowDolbyVision = tr.Limits.AllowDolbyVision
		if tr.Limits.ProfileConfiguredMaxHeight != nil {
			d.ProfileMaxHeight = *tr.Limits.ProfileConfiguredMaxHeight
		} else {
			d.ProfileMaxHeight = tr.Limits.ProfileMaxHeight
		}
	}
	if d.ChosenVersion == "" {
		for _, c := range tr.Candidates {
			if c.ReleaseID == tr.Winner {
				d.ChosenVersion = c.Name
				break
			}
		}
	}
	return d
}

func compactDecisionCandidates(tr Trace) []core.DecisionCandidate {
	cands := append([]CandidateTrace(nil), tr.Candidates...)
	sort.SliceStable(cands, func(i, j int) bool {
		ri, rj := decisionRank(tr.Winner, cands[i]), decisionRank(tr.Winner, cands[j])
		if ri != rj {
			return ri < rj
		}
		return cands[i].Score > cands[j].Score
	})
	out := make([]core.DecisionCandidate, 0, decisionCandidateCap)
	ceilings := 0
	for _, c := range cands {
		if len(out) >= decisionCandidateCap {
			break
		}
		rank := decisionRank(tr.Winner, c)
		if rank == 1 {
			if ceilings >= decisionCeilingCap {
				continue
			}
			ceilings++
		}
		out = append(out, core.DecisionCandidate{
			ReleaseID: c.ReleaseID, Name: c.Name, Height: c.Height, Size: c.Size,
			Score: c.Score, Rejected: c.Rejected, Reason: c.Reason,
			Healthy: c.Healthy, HealthChecked: c.HealthChecked,
		})
	}
	return out
}

func decisionRank(winner string, c CandidateTrace) int {
	switch {
	case c.ReleaseID != "" && c.ReleaseID == winner:
		return 0
	case c.Rejected && ceilingRejection(c.Reason):
		return 1
	case c.HealthChecked:
		return 2
	case c.localFile:
		return 3
	default:
		return 4
	}
}

func ceilingRejection(reason string) bool {
	switch reason {
	case ReasonAboveProfileMaxResolution, ReasonAboveClientMaxResolution, ReasonNeedsVideoTranscode, reasonDolbyVision, reasonHDR, "size too large for runtime":
		return true
	default:
		return false
	}
}

// logPlayDecision emits one structured decision record, without payload URLs.
func (s *Service) logPlayDecision(ctx context.Context, tr *Trace) {
	if !debuggate.Enabled(ctx, s.logger()) {
		return
	}
	type readiness struct {
		ID              string  `json:"id"`
		State           string  `json:"readiness"`
		Reason          string  `json:"reason,omitempty"`
		Score           float64 `json:"score"`
		RejectionReason string  `json:"rejection_reason,omitempty"`
	}
	candidates := make([]readiness, 0, len(tr.Candidates))
	why := ""
	if tr.Err != "" {
		why = "failed"
	}
	var devicePreference string
	videoEncodeRejected := false
	for _, c := range tr.Candidates {
		state := "not_checked"
		switch {
		case c.Rejected:
			state = "rejected"
		case c.AudioUnverified && (c.Healthy || c.ReleaseID == tr.Winner):
			state = audioUnverifiedReadiness
		case c.Healthy:
			state = "ready"
		case c.Attempted:
			state = "checking"
		}
		reason := ""
		if c.Reason != "" {
			reason = rejectionBucket(c)
		}
		candidate := readiness{ID: logredact.Fingerprint(c.ReleaseID), State: state, Reason: reason, Score: c.Score}
		if c.Rejected {
			candidate.RejectionReason = logredact.Source(c.Reason)
		}
		candidates = append(candidates, candidate)
		videoEncodeRejected = videoEncodeRejected || (c.Rejected && c.Reason == ReasonNeedsVideoTranscode)
		if c.ReleaseID == tr.Winner {
			devicePreference = c.DevicePreference
			why = reason
			if c.Route != "" {
				why = "routing_preference"
			}
			if why == "" && strings.Contains(c.CompatibilityReason, localFilePreferred) {
				why = localFilePreferred
			}
			if why == "" && c.AudioUnverified {
				why = audioUnverifiedReadiness
			}
			if why == "" {
				why = "highest ranked ready source"
			}
		}
	}
	if devicePreference == "" && tr.Winner != "" && videoEncodeRejected {
		devicePreference = "video-encode candidates were ineligible"
	}
	var chosen string
	if tr.Winner != "" {
		chosen = logredact.Fingerprint(tr.Winner)
	}
	s.logger().DebugContext(ctx, "resolver: play decision", "key", tr.TitleKey, "considered", len(candidates), "candidates", candidates, "chosen_ref", chosen, "why", why, "device_preference", devicePreference, "pin_status", logredact.String(tr.PinStatus), "time_to_decision", tr.TotalDuration, "search_time", tr.SearchDuration, "source_preparation_time", tr.SourcePreparationDuration, "failover", tr.Failover)
}

// sourceSelectionDetail is scoped to the result of this request, including
// concurrent plays by different viewers or devices.
func sourceSelectionDetail(tr *Trace, req core.ResolveRequest, res *core.Resolution, choice string) string {
	switch {
	case strings.HasPrefix(tr.PinStatus, "fell back:") || strings.HasPrefix(tr.PinStatus, "skipped: preferred release"):
		return "Preferred pin " + logredact.String(tr.PinStatus)
	case choice != "":
		return choice
	case tr.Pinned != "" && tr.Pinned == res.Release.ID:
		return "the owner's release override"
	case !core.IsAutoVersionSelector(req.Prefer) && res.MatchesVersion(req.Prefer):
		return "the version you picked"
	case res.AutoSelectionReason == core.AutoConnectionEstimate:
		return "the connection estimate favored this release"
	case res.AutoSelectionReason == core.AutoSourceDelivery:
		return "source delivery favored this release"
	case res.ValidationFallback || tr.Unverified:
		return "the preferred releases could not be verified in time"
	case res.SelectionDetail != "":
		return res.SelectionDetail
	}
	if tr.Limits != nil && !tr.Limits.AllowHDR && !tr.Limits.AllowDolbyVision {
		return "the active quality profile uses SDR"
	}
	if !req.Client.HDR10 && !req.Client.DolbyVision {
		return "the device declared no HDR or Dolby Vision support"
	}
	var hdrEligible, hdrFailed bool
	for _, c := range tr.Candidates {
		if c.ReleaseID == res.Release.ID && c.rangeFit > 0 {
			return "this release matched the device's HDR support and the active quality profile"
		}
		if c.rangeFit > 0 {
			hdrEligible = true
			hdrFailed = hdrFailed || c.Rejected
		}
	}
	switch {
	case hdrFailed:
		return "a higher-range candidate failed validation"
	case hdrEligible:
		return "the active quality and delivery preferences ranked this source higher"
	default:
		return "Auto found no eligible HDR or Dolby Vision source"
	}
}

func summarizeDiscovery(discovery []DiscoveryTrace) []string {
	if len(discovery) == 0 {
		return nil
	}
	out := make([]string, 0, len(discovery))
	for _, d := range discovery {
		label := d.Path
		if d.Rescue {
			label += "(rescue)"
		}
		out = append(out, fmt.Sprintf("%s:%d", label, d.Count))
	}
	return out
}

func rejectionBucket(c CandidateTrace) string {
	r := strings.ToLower(c.Reason)
	switch {
	case c.Reason == ReasonSetAsideSlow:
		return "delivery"
	case strings.Contains(r, "marked bad"),
		strings.Contains(r, "excluded"),
		strings.Contains(r, "release rejected for this title"),
		strings.HasPrefix(r, "runtime "),
		r == "blocked for this title by the owner",
		strings.Contains(r, "blocked term"),
		strings.Contains(r, "blocked group"),
		strings.Contains(r, "passworded"),
		r == "sample":
		return "blocklist"
	case c.HealthChecked && !c.Healthy,
		strings.Contains(r, "health"),
		strings.Contains(r, "nzb fetch"),
		strings.Contains(r, "not cached"),
		strings.Contains(r, "missing"),
		strings.Contains(r, "article"),
		strings.Contains(r, "timeout"):
		return "health"
	case strings.Contains(r, "size"),
		strings.Contains(r, "mb/min"),
		strings.Contains(r, "bytes"),
		strings.Contains(r, "too small"),
		r == "implausibly small",
		strings.Contains(r, "too large"):
		return "size"
	case strings.Contains(r, "resolution"),
		strings.Contains(r, "transcode"),
		strings.Contains(r, "not a video file"),
		c.Reason == core.ReasonNotMediaFile,
		strings.Contains(r, "score"),
		strings.Contains(r, "quality"),
		strings.Contains(r, "cam"),
		strings.Contains(r, "hdr"),
		strings.Contains(r, "dolby"),
		strings.Contains(r, "codec"),
		strings.Contains(r, "bitrate"):
		return "quality"
	case strings.Contains(r, "language"),
		strings.Contains(r, "audio"),
		strings.Contains(r, "dub"):
		return "language"
	case strings.Contains(r, "title"),
		strings.Contains(r, "year"),
		strings.Contains(r, "season"),
		strings.Contains(r, "episode"),
		strings.Contains(r, "mismatch"),
		strings.Contains(r, "imdb"),
		strings.Contains(r, "tmdb"),
		strings.Contains(r, "tvdb"),
		strings.Contains(r, "identity"):
		return "identity"
	default:
		return "other"
	}
}

func summarizeRejections(candidates []CandidateTrace) (int, map[string]int) {
	rejected := 0
	var summary map[string]int
	for _, c := range candidates {
		if !c.Rejected {
			continue
		}
		rejected++
		if summary == nil {
			summary = make(map[string]int)
		}
		summary[rejectionBucket(c)]++
	}
	return rejected, summary
}

func (s *Service) logResolveEnd(ctx context.Context, tr *Trace, resolved *core.Resolution, resolveErr error) {
	log := s.logger()
	if !debuggate.Enabled(ctx, log) {
		return
	}
	rejected, summary := summarizeRejections(tr.Candidates)
	attrs := []any{
		"title_key", tr.TitleKey,
		"speculative", tr.Speculative,
		"failover", tr.Failover,
		"candidates_total", len(tr.Candidates),
		"candidates_rejected", rejected,
		"search_ms", tr.SearchDuration.Milliseconds(),
		"prep_ms", tr.SourcePreparationDuration.Milliseconds(),
		"duration_ms", tr.TotalDuration.Milliseconds(),
	}
	if disc := summarizeDiscovery(tr.Discovery); len(disc) > 0 {
		attrs = append(attrs, "discovery", disc)
	}
	if len(summary) > 0 {
		attrs = append(attrs, "rejection_summary", summary)
	}
	if tr.PinStatus != "" {
		attrs = append(attrs, "pin_status", logredact.String(tr.PinStatus))
	}
	var bestReady *CandidateTrace
	for i := range tr.Candidates {
		c := &tr.Candidates[i]
		if c.Healthy && !c.Rejected && (bestReady == nil || c.Score > bestReady.Score) {
			bestReady = c
		}
	}
	if bestReady != nil {
		attrs = append(attrs, "best_ready_ref", logredact.Fingerprint(bestReady.ReleaseID), "best_ready_score", bestReady.Score)
	}
	if resolved != nil {
		attrs = append(attrs, "chosen_ref", logredact.Fingerprint(resolved.Release.ID))
		for _, c := range tr.Candidates {
			if c.ReleaseID == resolved.Release.ID {
				attrs = append(attrs, "chosen_score", c.Score, "chosen_fetch_ms", c.FetchDuration.Milliseconds(),
					"chosen_health_ms", c.HealthDuration.Milliseconds(), "chosen_health_checked", c.HealthChecked)
				break
			}
		}
	}
	if tr.Unverified {
		attrs = append(attrs, "unverified", true)
	}
	if resolveErr != nil {
		attrs = append(attrs, "outcome", logredact.ErrorKind(resolveErr))
	} else if tr.Err != "" && resolved == nil {
		attrs = append(attrs, "outcome", "failed")
	}
	log.Debug("resolver: resolve end", attrs...)
}

// rankedFallbackReason uses the order actually offered to validation. Scores
// displayed in the console do not include every profile or device preference.
func rankedFallbackReason(higher []candidate, tr *Trace) string {
	var untried bool
	for _, c := range higher {
		ct := tr.Candidates[c.trace]
		if ct.Rejected {
			continue
		}
		if ct.Attempted {
			return "Higher-ranked releases did not become ready in time."
		}
		untried = true
	}
	if untried {
		return ""
	}
	return "Higher-ranked releases did not pass their playback checks."
}
