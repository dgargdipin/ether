package adapters

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/textclip"
)

func noteKindSourceFailure(ctx context.Context, err error) {
	state := resolveSearchStateFrom(ctx)
	if state == nil || err == nil {
		return
	}
	if errors.Is(err, core.ErrBudgetExhausted) {
		noteResolveBudgetSkip(ctx, err)
		return
	}
	if !isPermanentReleaseFailure(err) {
		return
	}
	state.mu.Lock()
	state.candidatesFound = true
	state.mu.Unlock()
}

// kindDecisionError keeps History details off the playback error shown to clients.
type kindDecisionError struct {
	cause          error
	reason         string
	detail         string
	candidates     []resolver.CandidateTrace
	playbackReason core.PlaybackRejectionReason
	candidateCount int
}

func (e *kindDecisionError) Error() string { return e.cause.Error() }
func (e *kindDecisionError) Unwrap() error { return e.cause }

func (e *kindDecisionError) PlaybackProblemReason() core.PlaybackRejectionReason {
	return e.playbackReason
}

// PlaybackOwnerReason is read by Activity. Plugin diagnostic text stays in
// the detailed resolver trace.
func (e *kindDecisionError) PlaybackOwnerReason() string {
	if !errors.Is(e.cause, core.ErrKindCandidatesRejected) {
		return e.reason
	}
	reason := core.KindNoPlayableVersionMessage
	if e.candidateCount > 0 {
		reason += fmt.Sprintf(". Search results (%d)", e.candidateCount)
	}
	switch {
	case e.playbackReason == core.PlaybackRejectionSceneDateMismatch:
		reason += ". No version matched the scene date"
	case e.detail != "" && e.detail != "plugin_rejection_reason_missing":
		reason += ". " + e.detail
	}
	var causes []string
	for _, candidate := range e.candidates {
		if !slices.Contains(causes, candidate.Reason) {
			causes = append(causes, candidate.Reason)
			if len(causes) == 3 {
				break
			}
		}
	}
	if len(causes) > 0 {
		reason += ". " + strings.Join(causes, " · ")
	}
	return textclip.Bytes(reason, 512)
}

func (s *resolveSearchState) searchError(cause error, reason string) error {
	var names []string
	if s != nil {
		s.mu.Lock()
		for _, outcome := range s.searches {
			names = append(names, outcome.unanswered...)
		}
		s.mu.Unlock()
	}
	slices.Sort(names)
	return &kindDecisionError{cause: cause, reason: reason, detail: strings.Join(slices.Compact(names), ", ")}
}

type kindTraceViewerKey struct{}

func withKindTraceViewer(ctx context.Context, viewer *core.Viewer) context.Context {
	if viewer == nil {
		return ctx
	}
	return context.WithValue(ctx, kindTraceViewerKey{}, viewer.ID)
}

func (r *KindResolver) kindTrace(ctx context.Context, item core.KindItem) resolver.Trace {
	viewerID, _ := ctx.Value(kindTraceViewerKey{}).(int64)
	return resolver.Trace{PluginKind: true, TitleKey: item.Key, TitleName: logredact.Source(item.Title),
		UserID: viewerID, ClientID: core.SearchClientFrom(ctx)}
}

func (r *KindResolver) recordsKindTrace(ctx context.Context) bool {
	return r.resolver != nil && core.IndexerPurpose(ctx) == core.IndexerPurposePlayback &&
		!core.SpeculativeIndexerWork(ctx) && !core.IsBackgroundCheck(ctx)
}

func (r *KindResolver) recordKindSearch(ctx context.Context, pluginID string, item core.KindItem, log *core.SearchLog, elapsed time.Duration) {
	queries, dropped := log.Queries()
	if len(queries) == 0 {
		return
	}
	tr := r.kindTrace(ctx, item)
	tr.Queries, tr.QueriesDropped, tr.SearchDuration = queries, dropped, elapsed
	r.saveKindTrace(ctx, pluginID, tr)
}

func (r *KindResolver) recordKindDecision(ctx context.Context, pluginID string, item core.KindItem, winner core.PlayableSource, sources []core.PlayableSource, failover bool, skipReason string, err error, contractFailures ...kindstream.SourceFailure) {
	if !r.recordsKindTrace(ctx) {
		return
	}
	tr := r.kindTrace(ctx, item)
	tr.Failover = failover
	if err == nil {
		tr.PlaybackReason = r.cleanKindDiagnostic(ctx, pluginID, skipReason)
	} else {
		var failure *kindSourceOpenError
		if errors.As(err, &failure) {
			tr.PlaybackReason = failure.reason
		}
	}
	var decision *kindDecisionError
	switch {
	case errors.As(err, &decision):
		tr.Err, tr.Candidates = decision.reason, decision.candidates
		if decision.detail != "" {
			tr.Err += " (" + decision.detail + ")"
		}
	case err != nil:
		tr.Err = kindFailureReason(err)
	}
	if len(sources) > 0 || len(contractFailures) > 0 || err == nil {
		candidate := func(rel core.Release) resolver.CandidateTrace {
			// Some source IDs incorporate a download URL. History only needs
			// an opaque ID to join the winner to its candidate.
			id := fmt.Sprintf("kind:history:%x", sha256.Sum256([]byte(rel.ID)))
			return resolver.CandidateTrace{
				ReleaseID: id, Name: logredact.Source(rel.Name), Size: rel.Size,
				Indexer: rel.Indexer, IndexerID: rel.IndexerID,
			}
		}
		if err == nil {
			chosen := candidate(r.kindDiagnosticRelease(ctx, winner, item.Title))
			tr.Winner = chosen.ReleaseID
			tr.Candidates = append(tr.Candidates, chosen)
		}
		seen := map[string]bool{tr.Winner: true}
		for _, failed := range contractFailures {
			c := candidate(playableSourceRelease(failed.Source, item.Title))
			if !seen[c.ReleaseID] {
				var failure *kindDecisionError
				if errors.As(failed.Err, &failure) {
					c.Rejected, c.Attempted, c.Reason = true, true, failure.reason
					tr.Candidates = append(tr.Candidates, c)
					seen[c.ReleaseID] = true
				}
			}
		}
		for _, src := range sources {
			c := candidate(playableSourceRelease(src, item.Title))
			if !seen[c.ReleaseID] {
				tr.Candidates = append(tr.Candidates, c)
				seen[c.ReleaseID] = true
			}
		}
	}
	r.saveKindTrace(ctx, pluginID, tr)
}

func (r *KindResolver) saveKindTrace(ctx context.Context, pluginID string, tr resolver.Trace) {
	if r.mgr == nil {
		r.resolver.RecordKindDecision(ctx, tr, nil)
		return
	}
	r.resolver.RecordKindDecision(ctx, tr, func(ctx context.Context, value string) string {
		return r.mgr.RedactDiagnostic(ctx, pluginID, value)
	})
}

func (r *KindResolver) cleanKindDiagnostic(ctx context.Context, pluginID, text string) string {
	if text != "" && r.mgr != nil {
		text = r.mgr.RedactDiagnostic(ctx, pluginID, text)
	}
	return textclip.Bytes(strings.Join(strings.Fields(logredact.Source(text)), " "), 512)
}

// The source names are for History. Error and Unwrap preserve the public
// error and the classifications used by retries and client adapters.
type kindSourceOpenError struct {
	cause  error
	reason string
}

func (e *kindSourceOpenError) Error() string                 { return e.cause.Error() }
func (e *kindSourceOpenError) Unwrap() error                 { return e.cause }
func (e *kindSourceOpenError) PlaybackConsoleReason() string { return e.reason }

func (r *KindResolver) sourceOpenFailure(ctx context.Context, pluginID string, err error, failures []kindstream.SourceFailure) error {
	if len(failures) == 0 || errors.Is(err, context.Canceled) || errors.Is(err, core.ErrPreparing) ||
		errors.Is(err, core.ErrPrepareSlow) || errors.Is(err, core.ErrDownloadQueued) || errors.Is(err, core.ErrJobsBusy) ||
		errors.Is(err, core.ErrBudgetExhausted) || !core.SourceRetryAt(err).IsZero() {
		return err
	}
	var reasons []string
	for _, failed := range failures {
		if failed.Err == nil || errors.Is(failed.Err, context.Canceled) {
			continue
		}
		label := r.cleanKindDiagnostic(ctx, pluginID, failed.Source.Label)
		if label == "" {
			label = r.cleanKindDiagnostic(ctx, pluginID, r.playbackPluginName(ctx, pluginID))
		}
		if label == "" {
			label = "Source"
		}
		reason := textclip.Bytes(label, 96) + ": " + kindOpenFailureCause(failed.Err)
		if !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
			if len(reasons) == 3 {
				break
			}
		}
	}
	if len(reasons) == 0 {
		return err
	}
	return &kindSourceOpenError{cause: err, reason: strings.Join(reasons, " · ")}
}

func kindOpenFailureCause(err error) string {
	var probe *kindstream.ProbeStatusError
	if errors.As(err, &probe) {
		switch probe.Status {
		case http.StatusNotFound, http.StatusGone:
			return "file not found"
		case http.StatusUnauthorized, http.StatusForbidden:
			return "access was refused"
		case http.StatusTooManyRequests:
			return "asked Ether to slow down"
		case http.StatusRequestTimeout, http.StatusGatewayTimeout:
			return "took too long to respond"
		}
		if probe.Status >= 500 {
			return "the provider was unavailable"
		}
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "file not found"
	case errors.Is(err, os.ErrPermission):
		return "access was refused"
	case errors.Is(err, context.DeadlineExceeded):
		return "took too long to respond"
	case errors.Is(err, core.ErrArticleMissing):
		return "part of the file is missing"
	case errors.Is(err, core.ErrArticleCorrupt):
		return "part of the file is damaged"
	case errors.Is(err, core.ErrArchiveUnstreamable):
		return "the archive format cannot be played"
	case errors.Is(err, core.ErrWrongContent):
		return "the file did not match this title"
	default:
		return "could not open the file"
	}
}

func kindFailureReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, core.ErrPrepareSlow):
		return "timed out"
	case errors.Is(err, context.Canceled):
		return context.Canceled.Error()
	}
	var paused *core.IndexersPausedError
	if errors.As(err, &paused) {
		return "indexer paused after repeated failures"
	}
	for _, reason := range []error{
		core.ErrIndexerHostBusy, core.ErrBudgetExhausted, core.ErrKindCandidatesRejected, core.ErrArticleMissing,
		core.ErrArticleCorrupt, core.ErrNotAvailable, core.ErrDownloadQueued, core.ErrPreparing,
		core.ErrJobsBusy,
	} {
		if errors.Is(err, reason) {
			return reason.Error()
		}
	}
	if strings.Contains(err.Error(), kindstream.NoMatchingDumpMessage) {
		return kindstream.NoMatchingDumpMessage
	}
	if isPermanentReleaseFailure(err) {
		return core.ErrReleaseRejected.Error()
	}
	return core.ErrSourceUnavailable.Error()
}

// Read diagnostics independently so malformed optional fields cannot break
// an otherwise playable resolve reply.
func kindSourceSkipReason(body json.RawMessage) string {
	type diagnostic struct {
		SkipReason     json.RawMessage `json:"skipReason"`
		FallbackReason json.RawMessage `json:"fallbackReason"`
		Reason         json.RawMessage `json:"reason"`
	}
	var reply struct {
		diagnostic
		Debug diagnostic `json:"debug"`
	}
	_ = json.Unmarshal(body, &reply)
	for _, d := range []diagnostic{reply.diagnostic, reply.Debug} {
		for _, field := range []json.RawMessage{d.SkipReason, d.FallbackReason, d.Reason} {
			var reason string
			if json.Unmarshal(field, &reason) == nil && strings.TrimSpace(reason) != "" {
				return reason
			}
		}
	}
	return ""
}

type kindRejectionDetail struct {
	Title  string `json:"t"`
	Reason string `json:"why"`
}

type kindRejectionDiagnostics struct {
	Reason string `json:"reason"`
	Debug  struct {
		Reason   string                `json:"reason"`
		Rejected []kindRejectionDetail `json:"rejected"`
	} `json:"debug"`
}

func (r *KindResolver) kindRejection(ctx context.Context, pluginID string, reply json.RawMessage) *kindDecisionError {
	// Some resolvers include owner-configured indexer names in their prose.
	// Preserve the reasons and release titles without carrying those labels.
	var indexerNames []string
	if dir, ok := r.indexer.(core.IndexerDirectory); ok {
		for _, idx := range dir.EnabledIndexers() {
			for _, name := range []string{idx.ConfiguredName, idx.Indexer, idx.IndexerID} {
				if name != "" {
					indexerNames = append(indexerNames, regexp.QuoteMeta(name))
				}
			}
		}
	}
	var indexers *regexp.Regexp
	if len(indexerNames) > 0 {
		indexers, _ = regexp.Compile(`(?i)\b(?:` + strings.Join(indexerNames, "|") + `)\b`)
	}
	clean := func(value string) string {
		value = logredact.Source(value)
		if indexers != nil {
			value = indexers.ReplaceAllString(value, "[indexer]")
		}
		return textclip.Bytes(strings.Join(strings.Fields(value), " "), 512)
	}

	var diagnostics, reported kindRejectionDiagnostics
	if json.Unmarshal(reply, &reported) == nil {
		reported.Debug.Rejected = reported.Debug.Rejected[:min(len(reported.Debug.Rejected), 50)]
		raw, _ := json.Marshal(reported)
		if err := json.Unmarshal([]byte(r.mgr.RedactDiagnostic(ctx, pluginID, string(raw))), &diagnostics); err != nil {
			diagnostics = kindRejectionDiagnostics{}
		}
	}
	detail := clean(diagnostics.Reason)
	if detail == "" {
		detail = clean(diagnostics.Debug.Reason)
	}
	var candidates []resolver.CandidateTrace
	for _, candidate := range diagnostics.Debug.Rejected {
		if reason := clean(candidate.Reason); reason != "" {
			title := clean(candidate.Title)
			candidates = append(candidates, resolver.CandidateTrace{
				Name: title, Reason: reason, Rejected: true,
			})
		}
	}
	if detail == "" && len(candidates) == 0 {
		detail = "plugin_rejection_reason_missing"
	}
	// Recognize the existing resolver diagnostic without copying any of its
	// text or substitutions into the client error.
	var playbackReason core.PlaybackRejectionReason
	const sceneDateMismatch = "No indexed release matched this scene's date"
	if strings.HasPrefix(strings.TrimSpace(reported.Reason), sceneDateMismatch) ||
		strings.HasPrefix(strings.TrimSpace(reported.Debug.Reason), sceneDateMismatch) {
		playbackReason = core.PlaybackRejectionSceneDateMismatch
	}
	return &kindDecisionError{
		cause: core.ErrKindCandidatesRejected, reason: core.ErrKindCandidatesRejected.Error(),
		detail: detail, candidates: candidates, playbackReason: playbackReason,
	}
}

func (r *KindResolver) emptyKindResolve(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, item core.KindItem, part *int, key resolveFlightKey, state *resolveSearchState, excluded bool, reply json.RawMessage) (kindResolveResult, error) {
	if err := ctx.Err(); err != nil {
		return kindResolveResult{}, err
	}
	if state.indexerLookupLimitHit() {
		return kindResolveResult{}, core.ErrSourceUnavailable
	}
	if state.hasPending() {
		if state.playbackCtx != nil {
			return kindResolveResult{}, core.PreparingFromPending(250)
		}
		return kindResolveResult{}, core.PreparingFromPending(2000)
	}
	r.clearResolveProgress(key)
	state.mu.Lock()
	found, incomplete := state.candidatesFound, len(state.searches) > 0 || state.inFlight > 0
	budgetSkipped, answered := state.budgetSkipped, state.indexerAnswered
	candidateCount := len(state.searchCandidates)
	var timedOut, hostBusy bool
	for _, outcome := range state.searches {
		timedOut = timedOut || outcome.timedOut
		hostBusy = hostBusy || outcome.hostBusy
	}
	state.mu.Unlock()
	partialBudget := budgetSkipped && answered
	if found && key.source == "" && !excluded {
		rejection := r.kindRejection(ctx, rec.PluginID, reply)
		rejection.candidateCount = candidateCount
		if sources := r.recoverSceneCandidates(ctx, rec, item, part, state, rejection); len(sources) > 0 {
			return kindResolveResult{sources: sources}, nil
		}
		if !partialBudget {
			return kindResolveResult{}, rejection
		}
	}

	if partialBudget {
		// The sources that answered did not supply a playable result. Let the
		// client retry without recording a failed start or caching a miss.
		// Keep the diagnostic wrapper so the flight exits instead of polling
		// indexers that have already refused work for this request.
		return kindResolveResult{}, state.searchError(core.PreparingFromPending(2000), "")
	}

	if hostBusy {
		return kindResolveResult{}, &kindDecisionError{
			cause: core.PreparingFromPending(2000), reason: core.ErrIndexerHostBusy.Error(),
		}
	}
	if budgetSkipped {
		return kindResolveResult{}, state.budgetError()
	}
	if incomplete {
		reason := "media source temporarily unavailable (indexer search incomplete)"
		if timedOut {
			reason = "timed out"
		} else if err := state.indexerPause(); err != nil {
			return kindResolveResult{}, err
		}
		cause := core.PreparingFromPending(2000)
		if state.playbackCtx != nil && isKindTrack(rec, lib, item) && state.settledIncompleteSearch() {
			return kindResolveResult{}, state.searchError(core.ErrSourceUnavailable, reason)
		}
		return kindResolveResult{}, state.searchError(cause, reason)
	}
	if key.source == "" && !excluded {
		if !key.background && r.items != nil && ctx.Value(kindPriorityProbeKey{}) == nil {
			if isKindTrack(rec, lib, item) {
				_ = r.items.SaveTrackPartMiss(ctx, item.Ref, part)
			} else {
				_ = r.items.SaveNegativePartResolution(ctx, item.Ref, part)
			}
		}
	}
	return kindResolveResult{}, core.ErrNotAvailable
}
